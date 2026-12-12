package monitor

import (
	"context"
	"database/sql"
	"errors"
)

type HealthOverview struct {
	Window
	Probes    map[Probe]*ProbeOverview `json:"probes"`
	Hourly    []HealthHour             `json:"hourly"`
	Incidents []HealthIncident         `json:"incidents"`
	Link      []LinkCounters           `json:"link"`
	Gaps      []HealthGap              `json:"gaps"`
}

type ProbeOverview struct {
	Enabled         bool          `json:"enabled"`
	EnabledAt       *int64        `json:"enabledAt"`
	LastLiveAt      *int64        `json:"lastLiveAt"`
	Stale           bool          `json:"stale"`
	AcceptedThrough *int64        `json:"acceptedThrough"`
	Image           string        `json:"image,omitempty"`
	Checks          []LatestCheck `json:"checks"`
	Availability    *float64      `json:"availability"`
}

type LatestCheck struct {
	Name        string   `json:"name"`
	Waiting     bool     `json:"waiting"`
	Status      string   `json:"status,omitempty"`
	StatusSince *int64   `json:"statusSince,omitempty"`
	CollectedAt *int64   `json:"collectedAt,omitempty"`
	DurationMS  *int64   `json:"durationMs,omitempty"`
	Value       *float64 `json:"value,omitempty"`
	Reason      *string  `json:"reason,omitempty"`
}

type HealthHour struct {
	HourMS        int64    `json:"hourMs"`
	Probe         Probe    `json:"probe"`
	Check         string   `json:"check"`
	OK            int64    `json:"ok"`
	Warn          int64    `json:"warn"`
	Fail          int64    `json:"fail"`
	AvgDurationMS *float64 `json:"avgDurationMs"`
	ValueMin      *float64 `json:"valueMin"`
	ValueMax      *float64 `json:"valueMax"`
}

type HealthIncident struct {
	ID      int64  `json:"id"`
	Probe   Probe  `json:"probe"`
	Check   string `json:"check"`
	Level   string `json:"level"`
	Reason  string `json:"reason"`
	StartMS int64  `json:"startMs"`
	EndMS   *int64 `json:"endMs"`
}

type HealthGap struct {
	Probe   Probe `json:"probe"`
	StartMS int64 `json:"startMs"`
	EndMS   int64 `json:"endMs"`
}

func (r *Recorder) readProbes(tx *sql.Tx, now int64) (map[Probe]*ProbeOverview, error) {
	r.latestMu.RLock()
	defer r.latestMu.RUnlock()
	probes := make(map[Probe]*ProbeOverview)
	for probe, definitions := range probeChecks {
		view := &ProbeOverview{Checks: []LatestCheck{}}
		probes[probe] = view
		p, err := readProgress(tx, probe)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		view.Enabled = true
		view.EnabledAt, view.AcceptedThrough = &p.enabledAt, &p.acceptedThrough
		view.Stale = p.stale(probe, now)
		if p.liveMinute >= 0 {
			view.LastLiveAt = &p.lastLiveAt
		}
		latest := r.latest[probe]
		view.Image = latest.image
		for _, definition := range definitions {
			name := definition.name
			check, found := latest.checks[name]
			if probe == ExternalProbe && !found && (name == "stun_public" || attemptLimit(name) == 5 || name == "link") {
				continue
			}
			current := LatestCheck{Name: name, Waiting: !found || view.Stale || now-latest.collectedAt > 2*minuteMS}
			if !current.Waiting {
				current.Status = check.Status
				current.StatusSince, current.CollectedAt = &check.statusStart, &latest.collectedAt
				current.DurationMS, current.Value, current.Reason = check.DurationMS.ptr, check.Value.ptr, check.Reason.ptr
			}
			view.Checks = append(view.Checks, current)
		}
	}
	return probes, nil
}

func (r *Recorder) HealthOverview(ctx context.Context, window Window) (HealthOverview, error) {
	tx, err := r.store.read.BeginTx(ctx, nil)
	if err != nil {
		return HealthOverview{}, err
	}
	defer tx.Rollback()
	probes, err := r.readProbes(tx, window.EndMS)
	if err != nil {
		return HealthOverview{}, err
	}
	view := HealthOverview{Window: window, Probes: probes, Hourly: []HealthHour{}, Incidents: []HealthIncident{}, Gaps: []HealthGap{}}
	view.Link, err = readLink(ctx, tx, window)
	if err != nil {
		return HealthOverview{}, err
	}
	if err := view.readHours(ctx, tx); err != nil {
		return HealthOverview{}, err
	}
	incidents, err := tx.QueryContext(ctx, `SELECT id, probe, check_name, level, reason, start_ms, end_ms
FROM monitor_health_incidents WHERE start_ms < ? AND (end_ms IS NULL OR end_ms > ?)
ORDER BY start_ms DESC, id DESC LIMIT 200`, window.EndMS, window.StartMS)
	if err != nil {
		return HealthOverview{}, err
	}
	defer incidents.Close()
	for incidents.Next() {
		var incident HealthIncident
		if err := incidents.Scan(&incident.ID, &incident.Probe, &incident.Check, &incident.Level,
			&incident.Reason, &incident.StartMS, &incident.EndMS); err != nil {
			return HealthOverview{}, err
		}
		view.Incidents = append(view.Incidents, incident)
	}
	if err := incidents.Err(); err != nil {
		return HealthOverview{}, err
	}
	gaps, err := tx.QueryContext(ctx, `SELECT probe, start_ms, end_ms FROM monitor_health_gaps
WHERE start_ms < ? AND end_ms > ? ORDER BY start_ms DESC, probe`, window.EndMS, window.StartMS)
	if err != nil {
		return HealthOverview{}, err
	}
	defer gaps.Close()
	for gaps.Next() {
		var gap HealthGap
		if err := gaps.Scan(&gap.Probe, &gap.StartMS, &gap.EndMS); err != nil {
			return HealthOverview{}, err
		}
		view.Gaps = append(view.Gaps, gap)
	}
	return view, gaps.Err()
}

func (probe Probe) availabilityCheck() string {
	if probe == ExternalProbe {
		return "https"
	}
	return "server"
}

func (view *HealthOverview) readHours(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT hour_ts_ms, probe, check_name, ok, warn, fail,
1.0 * duration_sum_ms / NULLIF(duration_count, 0), value_min, value_max
FROM monitor_health_hourly WHERE hour_ts_ms >= ? AND hour_ts_ms < ?
ORDER BY hour_ts_ms, probe, check_name`, view.StartMS, view.EndMS)
	if err != nil {
		return err
	}
	defer rows.Close()
	available, total := make(map[Probe]int64), make(map[Probe]int64)
	for rows.Next() {
		var h HealthHour
		if err := rows.Scan(&h.HourMS, &h.Probe, &h.Check, &h.OK, &h.Warn, &h.Fail,
			&h.AvgDurationMS, &h.ValueMin, &h.ValueMax); err != nil {
			return err
		}
		view.Hourly = append(view.Hourly, h)
		if h.Check == h.Probe.availabilityCheck() {
			available[h.Probe] += h.OK + h.Warn
			total[h.Probe] += h.OK + h.Warn + h.Fail
		}
	}
	for probe, p := range view.Probes {
		p.Availability = ratio(available[probe], total[probe])
	}
	return rows.Err()
}
