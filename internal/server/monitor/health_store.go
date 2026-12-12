package monitor

import (
	"context"
	"database/sql"
	"time"
)

const healthSchema = `
CREATE TABLE monitor_health_probes (
  probe TEXT PRIMARY KEY,
  enabled_ms INTEGER NOT NULL,
  accepted_ms INTEGER NOT NULL,
  live_minute_ms INTEGER NOT NULL DEFAULT -1,
  live_received_ms INTEGER NOT NULL DEFAULT 0,
  stale_notified INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE monitor_health_state (
  probe TEXT NOT NULL,
  check_name TEXT NOT NULL,
  live INTEGER NOT NULL,
  non_ok_count INTEGER NOT NULL, non_ok_start_ms INTEGER NOT NULL,
  fail_count INTEGER NOT NULL, fail_start_ms INTEGER NOT NULL,
  ok_count INTEGER NOT NULL, ok_start_ms INTEGER NOT NULL,
  status_start_ms INTEGER NOT NULL,
  incident_id INTEGER NOT NULL,
  level TEXT NOT NULL, start_ms INTEGER NOT NULL,
  fail_notified INTEGER NOT NULL, warn_day TEXT NOT NULL,
  PRIMARY KEY (probe, live, check_name)
) STRICT;

CREATE TABLE monitor_health_hourly (
  hour_ts_ms INTEGER NOT NULL,
  probe TEXT NOT NULL,
  check_name TEXT NOT NULL,
  ok INTEGER NOT NULL, warn INTEGER NOT NULL, fail INTEGER NOT NULL,
  duration_sum_ms INTEGER NOT NULL, duration_count INTEGER NOT NULL,
  value_min REAL, value_max REAL,
  PRIMARY KEY (hour_ts_ms, probe, check_name)
) STRICT;

CREATE TABLE monitor_health_incidents (
  id INTEGER PRIMARY KEY,
  probe TEXT NOT NULL,
  check_name TEXT NOT NULL,
  level TEXT NOT NULL,
  reason TEXT NOT NULL,
  start_ms INTEGER NOT NULL, end_ms INTEGER
) STRICT;
CREATE INDEX monitor_health_incidents_start ON monitor_health_incidents (start_ms);

CREATE TABLE monitor_health_gaps (
  probe TEXT NOT NULL,
  start_ms INTEGER NOT NULL, end_ms INTEGER NOT NULL,
  PRIMARY KEY (probe, start_ms)
) STRICT;
`

func (s *store) initHealth(ctx context.Context, options Options) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for probe, enabled := range map[Probe]bool{HostProbe: options.HostProbe, ExternalProbe: options.ExternalProbe} {
		if enabled {
			now := options.Now()
			_, err = tx.Exec(`INSERT INTO monitor_health_probes (probe, enabled_ms, accepted_ms)
VALUES (?, ?, ?) ON CONFLICT(probe) DO NOTHING`, probe, now, minuteOf(now)-minuteMS)
		} else {
			// No future sample can close an incident from a disabled run.
			// Bound it at the end of recorded coverage, without a recovery alert.
			if _, err = tx.Exec(`UPDATE monitor_health_incidents SET end_ms =
  (SELECT accepted_ms + ? FROM monitor_health_probes WHERE probe = ?)
WHERE id IN (SELECT incident_id FROM monitor_health_state WHERE probe = ? AND live = 0 AND level != '')`,
				minuteMS, probe, probe); err != nil {
				return err
			}
			if _, err = tx.Exec("DELETE FROM monitor_health_state WHERE probe=?", probe); err != nil {
				return err
			}
			_, err = tx.Exec("DELETE FROM monitor_health_probes WHERE probe=?", probe)
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

type probeProgress struct {
	enabledAt, acceptedThrough, liveMinute, lastLiveAt int64
	staleNotified                                      bool
}

func readProgress(tx *sql.Tx, probe Probe) (probeProgress, error) {
	var p probeProgress
	err := tx.QueryRow(`SELECT enabled_ms, accepted_ms, live_minute_ms, live_received_ms, stale_notified
FROM monitor_health_probes WHERE probe=?`, probe).Scan(&p.enabledAt, &p.acceptedThrough, &p.liveMinute, &p.lastLiveAt, &p.staleNotified)
	return p, err
}

func readCheckStates(tx *sql.Tx, probe Probe, live bool) (map[string]checkState, error) {
	rows, err := tx.Query(`SELECT check_name, non_ok_count, non_ok_start_ms, fail_count, fail_start_ms,
ok_count, ok_start_ms, status_start_ms, incident_id, level, start_ms, fail_notified, warn_day
FROM monitor_health_state WHERE probe=? AND live=?`, probe, live)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := make(map[string]checkState)
	for rows.Next() {
		var name string
		var s checkState
		if err := rows.Scan(&name, &s.nonOK.count, &s.nonOK.start, &s.fail.count, &s.fail.start,
			&s.ok.count, &s.ok.start, &s.statusStart, &s.incidentID, &s.level, &s.start, &s.failNotified, &s.warnDay); err != nil {
			return nil, err
		}
		states[name] = s
	}
	return states, rows.Err()
}

func writeCheckStates(tx *sql.Tx, probe Probe, live bool, states map[string]checkState) error {
	for name, s := range states {
		_, err := tx.Exec(`INSERT OR REPLACE INTO monitor_health_state (
probe, check_name, live, non_ok_count, non_ok_start_ms, fail_count, fail_start_ms, ok_count, ok_start_ms,
status_start_ms, incident_id, level, start_ms, fail_notified, warn_day) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			probe, name, live, s.nonOK.count, s.nonOK.start, s.fail.count, s.fail.start, s.ok.count, s.ok.start,
			s.statusStart, s.incidentID, s.level, s.start, s.failNotified, s.warnDay)
		if err != nil {
			return err
		}
	}
	return nil
}

const upsertHealthHour = `INSERT INTO monitor_health_hourly (
hour_ts_ms, probe, check_name, ok, warn, fail, duration_sum_ms, duration_count, value_min, value_max)
VALUES (?, ?, ?, ?, ?, ?, COALESCE(?, 0), ?, ?, ?)
ON CONFLICT(hour_ts_ms, probe, check_name) DO UPDATE SET
  ok = ok + excluded.ok, warn = warn + excluded.warn, fail = fail + excluded.fail,
  duration_sum_ms = duration_sum_ms + excluded.duration_sum_ms,
  duration_count = duration_count + excluded.duration_count,
  value_min = COALESCE(min(value_min, excluded.value_min), value_min, excluded.value_min),
  value_max = COALESCE(max(value_max, excluded.value_max), value_max, excluded.value_max)`

func commitHistory(tx *sql.Tx, probe Probe, p *probeProgress, samples []healthSample) error {
	// The initial watermark already acknowledges minutes before enablement.
	for len(samples) > 0 && minuteOf(samples[0].collectedAt) <= p.acceptedThrough {
		samples = samples[1:]
	}
	if len(samples) == 0 {
		return nil
	}
	states, err := readCheckStates(tx, probe, false)
	if err != nil {
		return err
	}
	for _, sample := range samples {
		minute := minuteOf(sample.collectedAt)
		next := p.acceptedThrough + minuteMS
		if minute > next {
			if _, err := tx.Exec("INSERT INTO monitor_health_gaps VALUES (?, ?, ?)", probe, next, minute); err != nil {
				return err
			}
		}
		hour := hourStart(time.UnixMilli(sample.collectedAt))
		if err := sample.storeLink(tx, hour); err != nil {
			return err
		}
		for _, c := range sample.checks {
			if _, err := tx.Exec(upsertHealthHour, hour, probe, c.Name, c.Status == "ok", c.Status == "warn", c.Status == "fail",
				c.DurationMS.ptr, c.DurationMS.ptr != nil, c.Value.ptr, c.Value.ptr); err != nil {
				return err
			}
		}
		for _, definition := range probeChecks[probe] {
			name := definition.name
			check := sample.checks[name]
			before := states[name]
			// Retire a pre-upgrade aggregate without fabricating a port recovery.
			if name == "stun_public" && sample.hasPorts() {
				if before.incidentID != 0 {
					if _, err := tx.Exec("UPDATE monitor_health_incidents SET end_ms=? WHERE id=?", minute, before.incidentID); err != nil {
						return err
					}
				}
				states[name] = checkState{}
				continue
			}
			after := before.advance(probe, check.Status, sample.collectedAt, minute == next)
			if after.level != before.level {
				if err := recordIncident(tx, probe, check, before, &after); err != nil {
					return err
				}
			}
			states[name] = after
		}
		p.acceptedThrough = minute
	}
	return writeCheckStates(tx, probe, false, states)
}

func recordIncident(tx *sql.Tx, probe Probe, c healthCheck, before checkState, after *checkState) error {
	switch {
	case before.level == "":
		return tx.QueryRow(`INSERT INTO monitor_health_incidents(probe, check_name, level, reason, start_ms)
VALUES (?, ?, ?, ?, ?) RETURNING id`, probe, c.Name, after.level, *c.Reason.ptr, after.start).Scan(&after.incidentID)
	case after.level == "":
		_, err := tx.Exec("UPDATE monitor_health_incidents SET end_ms=? WHERE id=?", after.ok.start, before.incidentID)
		return err
	default:
		_, err := tx.Exec("UPDATE monitor_health_incidents SET level='fail', reason=? WHERE id=?", *c.Reason.ptr, before.incidentID)
		return err
	}
}
