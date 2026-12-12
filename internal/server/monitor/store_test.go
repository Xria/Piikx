package monitor

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testStore(t *testing.T, path string) *store {
	t.Helper()
	s, err := openStore(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.read.Close(); _ = s.db.Close() })
	return s
}

func dbExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func dbInt(t *testing.T, db *sql.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestStoreSchemaAndVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "monitor % 中文#.sqlite")
	s := testStore(t, path)
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	for pragma, want := range map[string]int64{"user_version": 1, "busy_timeout": 3000, "synchronous": 1} {
		if got := dbInt(t, s.db, "PRAGMA "+pragma); got != want {
			t.Errorf("%s = %d, want %d", pragma, got, want)
		}
	}
	var mode string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q, %v", mode, err)
	}
	rows, err := s.db.Query(`SELECT name, strict FROM pragma_table_list
          WHERE schema = 'main' AND name LIKE 'monitor_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		var strict bool
		if err := rows.Scan(&name, &strict); err != nil || !strict {
			t.Fatalf("table %q strict = %v, %v", name, strict, err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{"monitor_alert_deliveries", "monitor_events", "monitor_first_frame_buckets",
		"monitor_health_gaps", "monitor_health_hourly", "monitor_health_incidents", "monitor_health_link_hourly", "monitor_health_probes",
		"monitor_health_state", "monitor_hourly_stats", "monitor_quota_state", "monitor_write_state"}
	if !reflect.DeepEqual(tables, want) {
		t.Fatalf("monitor tables = %v, want %v", tables, want)
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	incompletePath := filepath.Join(t.TempDir(), "monitor.sqlite")
	incomplete := testStore(t, incompletePath)
	dbExec(t, incomplete.db, "DROP TABLE monitor_health_state")
	if _, err := openStore(t.Context(), incompletePath); err == nil || !strings.Contains(err.Error(), "incomplete monitor database schema") {
		t.Fatalf("opened an incomplete version 1 schema: %v", err)
	}
	reopened := testStore(t, path)
	dbExec(t, reopened.db, "PRAGMA user_version = 2")
	if err := reopened.db.Close(); err != nil {
		t.Fatal(err)
	}
	if future, err := openStore(context.Background(), path); err == nil {
		_ = future.db.Close()
		t.Fatal("opened a newer database")
	} else if !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("unexpected open error: %v", err)
	}
}

func TestStoreAggregates(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), "monitor.sqlite"))
	// 16:00 UTC is midnight of the next day in UTC+8.
	hour := time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC).UnixMilli()
	base := Event{TSMS: hour + 1, RoomID: "1234"}
	var batch []Event
	for _, kind := range []EventType{HostShareStarted, HostShareFailed, ViewerWatchFailed, ViewerAbandoned,
		ViewerWatchInterrupted, ViewerWatchRecovered, ViewerWatchLost, HostShareStopped,
		AgoraQuotaLow, AgoraQuotaExhausted, DebugReportSaved} {
		e := base
		e.Type = kind
		batch = append(batch, e)
	}
	durations := []int64{500, 501, 2000, 3000, 5000, 8000, 13000, 20000, 30000, 60000, 60001}
	routes := []string{"direct", "relay", "sfu", "agora"}
	for i, duration := range durations {
		e := base
		e.Type, e.RouteKind, e.DurationMS = ViewerWatchSucceeded, routes[i%len(routes)], duration
		batch = append(batch, e)
	}
	extra := base
	extra.Type, extra.TSMS = HostShareStarted, hour-1
	batch = append(batch, extra)
	if _, err := s.write(batch, 5, hour+10); err != nil {
		t.Fatal(err)
	}
	// A second transaction adds to the same counters and buckets.
	if _, err := s.write(batch[11:12], 2, hour+10); err != nil {
		t.Fatal(err)
	}
	if got := dbInt(t, s.db, "SELECT count(*) FROM monitor_events"); got != int64(len(batch)+3) {
		t.Fatalf("detail rows = %d", got)
	}
	query := `SELECT host_starts, host_failures, watch_success, watch_fail, watch_abandoned,
            interrupted, recovered, lost, route_direct, route_relay, route_sfu, route_agora, events_dropped
            FROM monitor_hourly_stats WHERE hour_ts_ms = ?`
	var counts [13]int
	var dest [13]any
	for i := range counts {
		dest[i] = &counts[i]
	}
	if err := s.db.QueryRow(query, hour).Scan(dest[:]...); err != nil {
		t.Fatal(err)
	}
	if want := [13]int{1, 1, 12, 1, 1, 1, 1, 1, 4, 3, 3, 2, 7}; counts != want {
		t.Fatalf("hourly stats = %v, want %v", counts, want)
	}
	if got := dbInt(t, s.db, "SELECT host_starts FROM monitor_hourly_stats WHERE hour_ts_ms = ?", hour-3_600_000); got != 1 {
		t.Errorf("previous hour host_starts = %d", got)
	}
	for _, bound := range []int64{500, 1000, 2000, 3000, 5000, 8000, 13000, 20000, 30000, 60000, 0} {
		want := int64(1)
		if bound == 500 {
			want = 2
		}
		if got := dbInt(t, s.db, "SELECT count FROM monitor_first_frame_buckets WHERE hour_ts_ms = ? AND upper_ms = ?", hour, bound); got != want {
			t.Errorf("bucket %d = %d, want %d", bound, got, want)
		}
	}
}

func TestFailureReportsPreferTriggeredUploadAcrossShares(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), "monitor.sqlite"))
	r := Recorder{store: s}
	at := time.Now()
	ts := at.UnixMilli() - 1000
	failure := Event{Type: ViewerWatchFailed, TSMS: ts, RoomID: "1234", ShareSeq: 1, ViewerSeq: 1}
	other := failure
	other.ViewerSeq = 2
	previous := failure
	previous.ShareSeq = 2
	lost := failure
	lost.Type = ViewerWatchLost
	host := Event{Type: DebugReportSaved, TSMS: ts + 20, RoomID: "1234", Reason: "host-manual", ReportFilename: "host-manual-20261212T220000.123456789+0800-r1234-123456789.json.gz"}
	viewer := Event{Type: DebugReportSaved, TSMS: ts + 500, RoomID: "1234", Reason: "viewer-auto", ReportFilename: "viewer-auto-20261212T220000.123456789+0800-r1234-123456789.json.gz",
		ReportFor: FailureRef{TSMS: ts, Type: ViewerWatchFailed, ShareSeq: 1, ViewerSeq: 1}}
	if _, err := s.write([]Event{failure, other, previous, lost, host}, 0, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := s.write([]Event{viewer}, 0, ts+500); err != nil {
		t.Fatal(err)
	}
	window, _ := ParseRange("24h", at)
	results, err := r.Failures(t.Context(), window, 10)
	if err != nil || len(results.Recent) != 4 {
		t.Fatalf("failures=%+v err=%v", results, err)
	}
	for i, f := range results.Recent {
		if i == 3 {
			if f.ReportFilename != viewer.ReportFilename || f.NearbyReportFilename != "" {
				t.Fatalf("missing exact report %+v", f)
			}
		} else if f.ReportFilename != "" || f.NearbyReportFilename != host.ReportFilename {
			t.Fatalf("unrelated report marked exact %+v", f)
		}
	}
}

func TestStorePrunesByAgeAndKeepsNewestRows(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), "monitor.sqlite"))
	const day = 86_400_000
	now := time.Date(2026, 12, 11, 16, 30, 0, 0, time.UTC).UnixMilli()
	event := Event{TSMS: now - 90*day, Type: ViewerWatchSucceeded, RoomID: "1234"}
	withinStatsRetention := event
	withinStatsRetention.TSMS = now - 366*day
	expiredStats := event
	expiredStats.TSMS = now - 367*day
	if _, err := s.write([]Event{event, withinStatsRetention, expiredStats}, 0, now); err != nil {
		t.Fatal(err)
	}
	if err := s.prune(now, 90); err != nil {
		t.Fatal(err)
	}
	for table, want := range map[string]int64{"monitor_events": 1, "monitor_hourly_stats": 2, "monitor_first_frame_buckets": 2} {
		if got := dbInt(t, s.db, "SELECT count(*) FROM "+table); got != want {
			t.Errorf("%s has %d rows, want %d", table, got, want)
		}
	}
	if got := dbInt(t, s.db, "SELECT min(hour_ts_ms) FROM monitor_hourly_stats"); got != withinStatsRetention.TSMS-1_800_000 {
		t.Fatalf("wrong hour survived pruning: %d", got)
	}
	dbExec(t, s.db, `WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n < 200002)
            INSERT INTO monitor_events (ts_ms, event_type, room_id, share_seq)
            SELECT ?, 'host_share_stopped', '1234', n FROM seq`, now)
	// Insert an older timestamp last to verify chronological pruning.
	dbExec(t, s.db, "INSERT INTO monitor_events (ts_ms, event_type, room_id) VALUES (?, 'host_share_stopped', '1234')", event.TSMS-1+day)
	if err := s.prune(now, 90); err != nil {
		t.Fatal(err)
	}
	if got := dbInt(t, s.db, "SELECT count(*) FROM monitor_events"); got != 200_000 {
		t.Errorf("capped row count = %d", got)
	}
	if got := dbInt(t, s.db, "SELECT min(share_seq) FROM monitor_events"); got != 3 {
		t.Errorf("oldest remaining ordinal = %d, want 3", got)
	}
}
