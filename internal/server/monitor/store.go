package monitor

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"time"

	_ "modernc.org/sqlite"

	"github.com/TNTcraftHIM/Piik/internal/diagnostics"
)

const schemaVersion = 1

const schema = `
CREATE TABLE monitor_events (
  id INTEGER PRIMARY KEY,
  ts_ms INTEGER NOT NULL,
  event_type TEXT NOT NULL,
  room_id TEXT NOT NULL,
  share_seq INTEGER NOT NULL DEFAULT 0,
  viewer_seq INTEGER NOT NULL DEFAULT 0,
  capture_mode TEXT NOT NULL DEFAULT '',
  route_policy TEXT NOT NULL DEFAULT '',
  route_kind TEXT NOT NULL DEFAULT '',
  attempted_routes TEXT NOT NULL DEFAULT '',
  reason TEXT NOT NULL DEFAULT '',
  duration_ms INTEGER NOT NULL DEFAULT 0,
  report_filename TEXT NOT NULL DEFAULT '',
  used_seconds REAL NOT NULL DEFAULT 0,
  budget_seconds REAL NOT NULL DEFAULT 0,
  dropped_count INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX monitor_events_time ON monitor_events (ts_ms);
CREATE INDEX monitor_events_type_time ON monitor_events (event_type, ts_ms);
CREATE INDEX monitor_events_room_time ON monitor_events (room_id, ts_ms);

CREATE TABLE monitor_hourly_stats (
  hour_ts_ms INTEGER PRIMARY KEY,
  host_starts INTEGER NOT NULL DEFAULT 0,
  host_failures INTEGER NOT NULL DEFAULT 0,
  watch_success INTEGER NOT NULL DEFAULT 0,
  watch_fail INTEGER NOT NULL DEFAULT 0,
  watch_abandoned INTEGER NOT NULL DEFAULT 0,
  interrupted INTEGER NOT NULL DEFAULT 0,
  recovered INTEGER NOT NULL DEFAULT 0,
  lost INTEGER NOT NULL DEFAULT 0,
  route_direct INTEGER NOT NULL DEFAULT 0,
  route_relay INTEGER NOT NULL DEFAULT 0,
  route_sfu INTEGER NOT NULL DEFAULT 0,
  route_agora INTEGER NOT NULL DEFAULT 0,
  events_dropped INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE monitor_first_frame_buckets (
  hour_ts_ms INTEGER NOT NULL,
  upper_ms INTEGER NOT NULL,
  count INTEGER NOT NULL,
  PRIMARY KEY (hour_ts_ms, upper_ms)
) STRICT;

CREATE TABLE monitor_alert_deliveries (
  id INTEGER PRIMARY KEY,
  ts_ms INTEGER NOT NULL,
  target TEXT NOT NULL,
  alert_kind TEXT NOT NULL,
  status TEXT NOT NULL,
  attempts INTEGER NOT NULL,
  latency_ms INTEGER NOT NULL,
  error_class TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX monitor_alert_deliveries_time ON monitor_alert_deliveries (ts_ms);
CREATE INDEX monitor_alert_deliveries_target_time ON monitor_alert_deliveries (target, ts_ms);

CREATE TABLE monitor_quota_state (
  event_type TEXT PRIMARY KEY,
  billing_month TEXT NOT NULL
) STRICT;

CREATE TABLE monitor_write_state (
  singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
  last_write_ms INTEGER NOT NULL
) STRICT;
` + healthSchema

type store struct {
	db   *sql.DB
	read *sql.DB
}

func openStore(ctx context.Context, path string) (_ *store, err error) {
	// Use a literal file URI and one connection, as the room database does.
	filename := (&url.URL{Path: filepath.ToSlash(path)}).EscapedPath()
	db, err := sql.Open("sqlite", "file:"+filename+"?_pragma=busy_timeout(3000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	defer func() {
		if err != nil {
			_ = db.Close()
		}
	}()

	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return nil, err
	}
	if version != 0 && version != schemaVersion {
		return nil, fmt.Errorf("unsupported monitor database version %d (current %d)", version, schemaVersion)
	}
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
		return nil, err
	}
	if mode != "wal" {
		return nil, fmt.Errorf("monitor database could not enable WAL (mode %s)", mode)
	}
	if version == 0 {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, schema+fmt.Sprintf("PRAGMA user_version = %d;", schemaVersion)); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	} else {
		// Version 1 was finalized before deployment. Reject a pre-release file
		// rather than serve monitoring with missing tables.
		var tables int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name IN
('monitor_events', 'monitor_hourly_stats', 'monitor_first_frame_buckets', 'monitor_alert_deliveries',
 'monitor_write_state', 'monitor_quota_state', 'monitor_health_probes', 'monitor_health_state',
 'monitor_health_hourly', 'monitor_health_incidents', 'monitor_health_gaps')`).Scan(&tables); err != nil {
			return nil, err
		}
		if tables != 11 {
			return nil, fmt.Errorf("incomplete monitor database schema version %d", version)
		}
	}
	// Additive counters keep deployed version-1 history usable on rollback.
	if _, err := db.ExecContext(ctx, linkSchema); err != nil {
		return nil, err
	}
	read, err := sql.Open("sqlite", "file:"+filename+"?mode=ro&_pragma=busy_timeout(3000)")
	if err != nil {
		return nil, err
	}
	read.SetMaxOpenConns(4)
	return &store{db: db, read: read}, nil
}

const insertEvent = `INSERT INTO monitor_events (
  ts_ms, event_type, room_id, share_seq, viewer_seq, capture_mode,
  route_policy, route_kind, attempted_routes, reason, duration_ms, report_filename, used_seconds, budget_seconds
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

const upsertHour = `INSERT INTO monitor_hourly_stats (
  hour_ts_ms, host_starts, host_failures, watch_success, watch_fail, watch_abandoned,
  interrupted, recovered, lost, route_direct, route_relay, route_sfu, route_agora, events_dropped
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(hour_ts_ms) DO UPDATE SET
  host_starts = host_starts + excluded.host_starts,
  host_failures = host_failures + excluded.host_failures,
  watch_success = watch_success + excluded.watch_success,
  watch_fail = watch_fail + excluded.watch_fail,
  watch_abandoned = watch_abandoned + excluded.watch_abandoned,
  interrupted = interrupted + excluded.interrupted,
  recovered = recovered + excluded.recovered,
  lost = lost + excluded.lost,
  route_direct = route_direct + excluded.route_direct,
  route_relay = route_relay + excluded.route_relay,
  route_sfu = route_sfu + excluded.route_sfu,
  route_agora = route_agora + excluded.route_agora,
  events_dropped = events_dropped + excluded.events_dropped`

const upsertBucket = `INSERT INTO monitor_first_frame_buckets (hour_ts_ms, upper_ms, count)
VALUES (?, ?, ?) ON CONFLICT(hour_ts_ms, upper_ms) DO UPDATE SET count = count + excluded.count`

// The last slot holds samples above every upper bound and is stored as 0.
var firstFrameBounds = [...]int64{500, 1000, 2000, 3000, 5000, 8000, 13000, 20000, 30000, 60000}

func (h *rollup) add(event Event) bool {
	switch event.Type {
	case HostShareStarted:
		h.ShareStarts++
	case HostShareFailed:
		h.HostFailures++
	case ViewerWatchSucceeded:
		h.WatchSuccess++
		switch event.RouteKind {
		case "direct":
			h.Routes.Direct++
		case "relay":
			h.Routes.Relay++
		case "sfu":
			h.Routes.SFU++
		case "agora":
			h.Routes.Agora++
		}
		bucket := sort.Search(len(firstFrameBounds), func(i int) bool { return event.DurationMS <= firstFrameBounds[i] })
		h.buckets[bucket]++
	case ViewerWatchFailed:
		h.WatchFail++
	case ViewerAbandoned:
		h.WatchAbandoned++
	case ViewerWatchInterrupted:
		h.Interrupted++
	case ViewerWatchRecovered:
		h.Recovered++
	case ViewerWatchLost:
		h.Lost++
	default:
		return false
	}
	return true
}

func hourStart(t time.Time) int64 {
	local := t.In(diagnostics.UTC8())
	return time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), 0, 0, 0, local.Location()).UnixMilli()
}

// Return only newly committed quota crossings. The two watermarks survive
// pruning of details, including when retention is shorter than a month.
func (s *store) write(events []Event, dropped, nowMS int64) ([]Event, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var alerts []Event
	hours := make(map[int64]rollup)
	for _, event := range events {
		if event.Type == AgoraQuotaLow || event.Type == AgoraQuotaExhausted {
			month := time.UnixMilli(event.TSMS).In(diagnostics.UTC8()).Format("2006-01")
			res, err := tx.Exec(`INSERT INTO monitor_quota_state VALUES (?,?)
ON CONFLICT(event_type) DO UPDATE SET billing_month=excluded.billing_month
WHERE billing_month < excluded.billing_month`, event.Type, month)
			if err != nil {
				return nil, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return nil, err
			}
			if n == 0 {
				continue
			}
			alerts = append(alerts, event)
		}
		if _, err := tx.Exec(insertEvent, event.TSMS, event.Type, event.RoomID, event.ShareSeq, event.ViewerSeq,
			event.CaptureMode, event.RoutePolicy, event.RouteKind, event.AttemptedRoutes, event.Reason,
			event.DurationMS, event.ReportFilename, event.UsedSeconds, event.BudgetSeconds); err != nil {
			return nil, err
		}
		if ref := event.ReportFor; ref.Type != "" {
			if _, err := tx.Exec(`UPDATE monitor_events SET report_filename=?
WHERE room_id=? AND ts_ms=? AND event_type=? AND share_seq=? AND viewer_seq=?`,
				event.ReportFilename, event.RoomID, ref.TSMS, ref.Type, ref.ShareSeq, ref.ViewerSeq); err != nil {
				return nil, err
			}
		}
		hour := hourStart(time.UnixMilli(event.TSMS))
		stats := hours[hour]
		if stats.add(event) {
			hours[hour] = stats
		}
	}
	if dropped > 0 {
		// Keep the commit time for digests scheduled between whole hours.
		if _, err := tx.Exec(`INSERT INTO monitor_events(ts_ms,event_type,room_id,dropped_count)
VALUES (?, 'events_dropped','',?)`, nowMS, dropped); err != nil {
			return nil, err
		}
		hour := hourStart(time.UnixMilli(nowMS))
		stats := hours[hour]
		stats.dropped = dropped
		hours[hour] = stats
	}
	for hour, h := range hours {
		if _, err := tx.Exec(upsertHour, hour, h.ShareStarts, h.HostFailures, h.WatchSuccess, h.WatchFail, h.WatchAbandoned,
			h.Interrupted, h.Recovered, h.Lost, h.Routes.Direct, h.Routes.Relay, h.Routes.SFU, h.Routes.Agora, h.dropped); err != nil {
			return nil, err
		}
		for i, count := range h.buckets {
			if count == 0 {
				continue
			}
			var upper int64
			if i < len(firstFrameBounds) {
				upper = firstFrameBounds[i]
			}
			if _, err := tx.Exec(upsertBucket, hour, upper, count); err != nil {
				return nil, err
			}
		}
	}
	if err := commitMonitorWrite(tx, nowMS); err != nil {
		return nil, err
	}
	return alerts, nil
}

func (s *store) writeDelivery(result Delivery, nowMS int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO monitor_alert_deliveries
(ts_ms, target, alert_kind, status, attempts, latency_ms, error_class) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		result.TimestampMS, result.Target, result.AlertKind, result.Status, result.Attempts, result.LatencyMS, result.ErrorClass); err != nil {
		return err
	}
	return commitMonitorWrite(tx, nowMS)
}

func commitMonitorWrite(tx *sql.Tx, nowMS int64) error {
	if _, err := tx.Exec(`INSERT INTO monitor_write_state VALUES (1, ?)
ON CONFLICT(singleton) DO UPDATE SET last_write_ms = excluded.last_write_ms`, nowMS); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) prune(nowMS int64, retentionDays int) error {
	const dayMS = int64(24 * time.Hour / time.Millisecond)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	eventCutoff := nowMS - int64(retentionDays)*dayMS
	hourCutoff := hourStart(time.UnixMilli(nowMS - 366*dayMS))
	for _, deletion := range []struct {
		query string
		arg   int64
	}{
		{"DELETE FROM monitor_events WHERE ts_ms < ?", eventCutoff},
		{`DELETE FROM monitor_events WHERE id IN (
            SELECT id FROM monitor_events ORDER BY ts_ms DESC, id DESC LIMIT -1 OFFSET ?
          )`, 200_000},
		{"DELETE FROM monitor_hourly_stats WHERE hour_ts_ms < ?", hourCutoff},
		{"DELETE FROM monitor_first_frame_buckets WHERE hour_ts_ms < ?", hourCutoff},
		{"DELETE FROM monitor_health_hourly WHERE hour_ts_ms < ?", hourCutoff},
		{"DELETE FROM monitor_health_link_hourly WHERE hour_ts_ms < ?", hourCutoff},
		{"DELETE FROM monitor_health_incidents WHERE end_ms < ?", nowMS - 366*dayMS},
		{"DELETE FROM monitor_health_gaps WHERE end_ms < ?", nowMS - 366*dayMS},
		{"DELETE FROM monitor_alert_deliveries WHERE ts_ms < ?", nowMS - 30*dayMS},
	} {
		if _, err := tx.Exec(deletion.query, deletion.arg); err != nil {
			return err
		}
	}
	return tx.Commit()
}
