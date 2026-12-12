package monitor

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/diagnostics"
)

type Window struct {
	Range   string `json:"range"`
	StartMS int64  `json:"startMs"`
	EndMS   int64  `json:"endMs"`
	step    time.Duration
	slots   int
}

func ParseRange(value string, now time.Time) (Window, error) {
	var step time.Duration
	var slots int
	switch value {
	case "24h":
		step, slots = time.Hour, 24
	case "7d":
		step, slots = 6*time.Hour, 28
	case "30d":
		step, slots = 24*time.Hour, 30
	default:
		return Window{}, errors.New("range must be 24h, 7d or 30d")
	}
	end := now.UnixMilli()
	last := time.UnixMilli(end - 1).In(diagnostics.UTC8())
	start := midnight(last).Add(time.Duration(last.Hour()) * time.Hour / step * step)
	return Window{Range: value, StartMS: start.Add(-time.Duration(slots-1) * step).UnixMilli(), EndMS: end,
		step: step, slots: slots}, nil
}

func midnight(at time.Time) time.Time {
	local := at.In(diagnostics.UTC8())
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
}

type RouteCounts struct {
	Direct int64 `json:"direct"`
	Relay  int64 `json:"relay"`
	SFU    int64 `json:"sfu"`
	Agora  int64 `json:"agora"`
}

type Counts struct {
	ShareStarts    int64       `json:"shareStarts"`
	HostFailures   int64       `json:"hostFailures"`
	WatchSuccess   int64       `json:"watchSuccess"`
	WatchFail      int64       `json:"watchFail"`
	WatchAbandoned int64       `json:"watchAbandoned"`
	Interrupted    int64       `json:"interrupted"`
	Recovered      int64       `json:"recovered"`
	Lost           int64       `json:"lost"`
	Routes         RouteCounts `json:"routes"`
}

type FirstFrame struct {
	P50MS       *int64 `json:"p50Ms"`
	P90MS       *int64 `json:"p90Ms"`
	P50AboveMax bool   `json:"p50AboveMax,omitempty"`
	P90AboveMax bool   `json:"p90AboveMax,omitempty"`
}

type rollup struct {
	Counts
	dropped int64
	buckets [len(firstFrameBounds) + 1]int64
}

func ratio(count, total int64) *float64 {
	if total == 0 {
		return nil
	}
	value := float64(count) / float64(total)
	return &value
}

func (r rollup) firstFrame() FirstFrame {
	var samples int64
	for _, count := range r.buckets {
		samples += count
	}
	if samples < 5 {
		return FirstFrame{}
	}
	percentile := func(rank int64) (*int64, bool) {
		for i, upper := range firstFrameBounds {
			rank -= r.buckets[i]
			if rank <= 0 {
				return &upper, false
			}
		}
		return &firstFrameBounds[len(firstFrameBounds)-1], true
	}
	p50, above50 := percentile((samples + 1) / 2)
	p90, above90 := percentile((samples*9 + 9) / 10)
	return FirstFrame{p50, p90, above50, above90}
}

// readRollups groups the durable hourly totals and histograms in one WAL snapshot.
// A single slot accepts the whole window, including a partial day for the digest.
func readRollups(ctx context.Context, tx *sql.Tx, window Window, slots int) ([]rollup, error) {
	result := make([]rollup, slots)
	forHour := func(hour int64) *rollup {
		if slots == 1 {
			return &result[0]
		}
		return &result[(hour-window.StartMS)/window.step.Milliseconds()]
	}
	rows, err := tx.QueryContext(ctx, `SELECT hour_ts_ms, host_starts, host_failures, watch_success, watch_fail, watch_abandoned,
interrupted, recovered, lost, route_direct, route_relay, route_sfu, route_agora, events_dropped
FROM monitor_hourly_stats WHERE hour_ts_ms >= ? AND hour_ts_ms < ?`, window.StartMS, window.EndMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var hour int64
		var h rollup
		if err := rows.Scan(&hour, &h.ShareStarts, &h.HostFailures, &h.WatchSuccess, &h.WatchFail, &h.WatchAbandoned, &h.Interrupted,
			&h.Recovered, &h.Lost, &h.Routes.Direct, &h.Routes.Relay, &h.Routes.SFU, &h.Routes.Agora, &h.dropped); err != nil {
			return nil, err
		}
		r := forHour(hour)
		r.ShareStarts += h.ShareStarts
		r.HostFailures += h.HostFailures
		r.WatchSuccess += h.WatchSuccess
		r.WatchFail += h.WatchFail
		r.WatchAbandoned += h.WatchAbandoned
		r.Interrupted += h.Interrupted
		r.Recovered += h.Recovered
		r.Lost += h.Lost
		r.Routes.Direct += h.Routes.Direct
		r.Routes.Relay += h.Routes.Relay
		r.Routes.SFU += h.Routes.SFU
		r.Routes.Agora += h.Routes.Agora
		r.dropped += h.dropped
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	frames, err := tx.QueryContext(ctx, `SELECT hour_ts_ms, upper_ms, count FROM monitor_first_frame_buckets
WHERE hour_ts_ms >= ? AND hour_ts_ms < ?`, window.StartMS, window.EndMS)
	if err != nil {
		return nil, err
	}
	defer frames.Close()
	for frames.Next() {
		var hour, upper, count int64
		if err := frames.Scan(&hour, &upper, &count); err != nil {
			return nil, err
		}
		index := len(firstFrameBounds)
		if upper != 0 {
			index = sort.Search(len(firstFrameBounds), func(i int) bool { return firstFrameBounds[i] >= upper })
		}
		forHour(hour).buckets[index] += count
	}
	return result, frames.Err()
}

type Overview struct {
	Window
	Counts
	SuccessRate    *float64   `json:"successRate"`
	SuccessSamples int64      `json:"successSamples"`
	DirectShare    *float64   `json:"directShare"`
	FirstFrame     FirstFrame `json:"firstFrame"`
	SelfCheck      SelfCheck  `json:"selfCheck"`
}

type SelfCheck struct {
	EventsDropped int64          `json:"eventsDropped"`
	LastWriteMS   *int64         `json:"lastWriteMs"`
	Targets       []TargetStatus `json:"targets"`
}

type TargetStatus struct {
	Target       string    `json:"target"`
	LastDelivery *Delivery `json:"lastDelivery"`
}

func (r *Recorder) Overview(ctx context.Context, window Window) (Overview, error) {
	tx, err := r.store.read.BeginTx(ctx, nil)
	if err != nil {
		return Overview{}, err
	}
	defer tx.Rollback()
	totals, err := readRollups(ctx, tx, window, 1)
	if err != nil {
		return Overview{}, err
	}
	total := totals[0]
	self := SelfCheck{EventsDropped: total.dropped, Targets: []TargetStatus{}}
	err = tx.QueryRowContext(ctx, `SELECT last_write_ms FROM monitor_write_state WHERE singleton = 1`).Scan(&self.LastWriteMS)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Overview{}, err
	}
	if r.alerts != nil {
		for _, target := range r.alerts.targets {
			status := TargetStatus{Target: target.name}
			delivery := Delivery{Target: target.name}
			err := tx.QueryRowContext(ctx, `SELECT ts_ms, alert_kind, status, attempts, latency_ms, error_class
FROM monitor_alert_deliveries WHERE target = ? ORDER BY ts_ms DESC, id DESC LIMIT 1`, target.name).Scan(
				&delivery.TimestampMS, &delivery.AlertKind, &delivery.Status, &delivery.Attempts, &delivery.LatencyMS, &delivery.ErrorClass)
			if err == nil {
				status.LastDelivery = &delivery
			} else if !errors.Is(err, sql.ErrNoRows) {
				return Overview{}, err
			}
			self.Targets = append(self.Targets, status)
		}
	}
	samples := total.WatchSuccess + total.WatchFail
	return Overview{Window: window, Counts: total.Counts, SuccessRate: ratio(total.WatchSuccess, samples), SuccessSamples: samples,
		DirectShare: ratio(total.Routes.Direct, total.Routes.Direct+total.Routes.Relay+total.Routes.SFU+total.Routes.Agora),
		FirstFrame:  total.firstFrame(), SelfCheck: self}, nil
}

type Series struct {
	Window
	BucketHours int      `json:"bucketHours"`
	Buckets     []Bucket `json:"buckets"`
}

type Bucket struct {
	StartMS int64 `json:"startMs"`
	Counts
	FirstFrame FirstFrame `json:"firstFrame"`
}

func (r *Recorder) Series(ctx context.Context, window Window) (Series, error) {
	tx, err := r.store.read.BeginTx(ctx, nil)
	if err != nil {
		return Series{}, err
	}
	defer tx.Rollback()
	totals, err := readRollups(ctx, tx, window, window.slots)
	if err != nil {
		return Series{}, err
	}
	series := Series{Window: window, BucketHours: int(window.step / time.Hour), Buckets: make([]Bucket, len(totals))}
	for i, total := range totals {
		series.Buckets[i] = Bucket{StartMS: window.StartMS + int64(i)*window.step.Milliseconds(), Counts: total.Counts,
			FirstFrame: total.firstFrame()}
	}
	return series, nil
}

type Failure struct {
	TimestampMS          int64     `json:"timestampMs"`
	EventType            EventType `json:"eventType"`
	Room                 string    `json:"room"`
	ViewerSeq            int64     `json:"viewerSeq"`
	RoutePolicy          string    `json:"routePolicy"`
	Reason               string    `json:"reason"`
	AttemptedRoutes      []string  `json:"attemptedRoutes"`
	DurationMS           int64     `json:"durationMs"`
	ReportFilename       string    `json:"reportFilename,omitempty"`
	NearbyReportFilename string    `json:"nearbyReportFilename,omitempty"`
}

type FailureReason struct {
	Reason string `json:"reason"`
	Count  int64  `json:"count"`
}

type Failures struct {
	Window
	Reasons []FailureReason `json:"reasons"`
	Recent  []Failure       `json:"recent"`
}

const failureFilter = `e.event_type IN ('host_share_failed', 'viewer_watch_failed', 'viewer_watch_lost') AND e.ts_ms >= ? AND e.ts_ms < ?`

func (r *Recorder) Failures(ctx context.Context, window Window, limit int) (Failures, error) {
	tx, err := r.store.read.BeginTx(ctx, nil)
	if err != nil {
		return Failures{}, err
	}
	defer tx.Rollback()
	result := Failures{Window: window, Reasons: []FailureReason{}}
	rows, err := tx.QueryContext(ctx, `SELECT e.reason, count(*) FROM monitor_events e WHERE `+failureFilter+
		` GROUP BY e.reason ORDER BY count(*) DESC, e.reason`, window.StartMS, window.EndMS)
	if err != nil {
		return Failures{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var reason FailureReason
		if err := rows.Scan(&reason.Reason, &reason.Count); err != nil {
			return Failures{}, err
		}
		result.Reasons = append(result.Reasons, reason)
	}
	if err := rows.Err(); err != nil {
		return Failures{}, err
	}
	result.Recent, err = readFailures(ctx, tx, window, limit)
	return result, err
}

func readFailures(ctx context.Context, tx *sql.Tx, window Window, limit int) ([]Failure, error) {
	rows, err := tx.QueryContext(ctx, `SELECT e.ts_ms, e.event_type, e.room_id, e.viewer_seq,
e.route_policy, e.reason, e.attempted_routes, e.duration_ms, e.report_filename, CASE WHEN e.report_filename = '' THEN COALESCE((
  SELECT nearby.report_filename FROM (
    SELECT d.report_filename, abs(d.ts_ms - e.ts_ms) AS distance
    FROM monitor_events d WHERE d.room_id = e.room_id
      AND d.event_type = 'debug_report_saved' AND d.report_filename <> ''
      AND d.ts_ms BETWEEN e.ts_ms - 600000 AND e.ts_ms + 600000
    ORDER BY distance, d.ts_ms DESC, d.id DESC LIMIT 1
  ) nearby), '') ELSE '' END
FROM monitor_events e WHERE `+failureFilter+` ORDER BY e.ts_ms DESC, e.id DESC LIMIT ?`, window.StartMS, window.EndMS, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Failure{}
	for rows.Next() {
		var failure Failure
		var routes string
		if err := rows.Scan(&failure.TimestampMS, &failure.EventType, &failure.Room, &failure.ViewerSeq, &failure.RoutePolicy,
			&failure.Reason, &routes, &failure.DurationMS, &failure.ReportFilename, &failure.NearbyReportFilename); err != nil {
			return nil, err
		}
		failure.AttemptedRoutes = []string{}
		if routes != "" {
			failure.AttemptedRoutes = strings.Split(routes, ",")
		}
		result = append(result, failure)
	}
	return result, rows.Err()
}
