package monitor

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testRecorder(t *testing.T, options Options) *Recorder {
	t.Helper()
	r, err := Open(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(context.Background()) })
	return r
}

func readDatabase(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=busy_timeout(3000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func waitForEvents(t *testing.T, db *sql.DB, want int64, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		got := dbInt(t, db, "SELECT count(*) FROM monitor_events")
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("committed %d events, want %d", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRecorderFlushesAndCloses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "monitor.sqlite")
	var logs bytes.Buffer
	r := testRecorder(t, Options{DatabasePath: path, RetentionDays: 90, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	db := readDatabase(t, path)
	event := Event{Type: HostShareStarted, RoomID: "1234", TSMS: time.Now().UnixMilli(), CaptureMode: "native"}
	for range batchSize {
		r.Record(event)
	}
	waitForEvents(t, db, batchSize, flushInterval/2)

	invalid := event
	invalid.Reason = "private report body=some text"
	r.Record(invalid)
	r.Record(event)
	waitForEvents(t, db, batchSize+1, 3*flushInterval)

	for range 3 {
		r.Record(event)
	}
	// Race a detail-only producer with Close. All earlier starts must survive.
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		stopped := event
		stopped.Type = HostShareStopped
		for range queueCapacity {
			r.Record(stopped)
		}
	}()
	for range 2 {
		if err := r.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	<-producerDone
	r.Record(event)
	if got := dbInt(t, db, "SELECT count(*) FROM monitor_events WHERE event_type = 'host_share_started'"); got != batchSize+4 {
		t.Fatalf("host starts after close = %d, want %d", got, batchSize+4)
	}
	if got := logs.String(); !strings.Contains(got, "Monitor rejected invalid events") || strings.Contains(got, "private report body") {
		t.Fatalf("unexpected validation log: %s", got)
	}
}

func TestRecorderCountsOverflowInCommitHour(t *testing.T) {
	path := filepath.Join(t.TempDir(), "monitor.sqlite")
	commitTime := time.Date(2026, 12, 12, 16, 20, 0, 0, time.UTC)
	begin := make(chan struct{})
	r := testRecorder(t, Options{DatabasePath: path, RetentionDays: 90, Now: func() int64 {
		<-begin
		return commitTime.UnixMilli()
	}})
	t.Cleanup(func() {
		select {
		case <-begin:
		default:
			close(begin)
		}
	})
	db := readDatabase(t, path)
	event := Event{Type: HostShareStarted, RoomID: "1234", TSMS: commitTime.Add(-time.Hour).UnixMilli()}
	for range queueCapacity + 5 {
		r.Record(event)
	}
	close(begin)
	waitForEvents(t, db, queueCapacity+1, 5*time.Second)
	commitHour := commitTime.Truncate(time.Hour).UnixMilli()
	if got := dbInt(t, db, "SELECT events_dropped FROM monitor_hourly_stats WHERE hour_ts_ms = ?", commitHour); got != 5 {
		t.Errorf("overflow count = %d, want 5", got)
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := dbInt(t, db, "SELECT sum(events_dropped) FROM monitor_hourly_stats"); got != 5 {
		t.Errorf("total drop count after close = %d, want 5", got)
	}
}

func TestRecorderRollsBackFailedBatchAndKeepsWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "monitor.sqlite")
	var logs bytes.Buffer
	r := testRecorder(t, Options{DatabasePath: path, RetentionDays: 90, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	db := readDatabase(t, path)
	dbExec(t, db, `CREATE TRIGGER reject_first_frame BEFORE INSERT ON monitor_first_frame_buckets
            BEGIN SELECT RAISE(ABORT, 'injected write failure'); END`)
	event := Event{Type: ViewerWatchSucceeded, RoomID: "1234", TSMS: time.Now().UnixMilli(), RouteKind: "direct"}
	for range batchSize {
		r.Record(event)
	}
	// The next complete batch provides a commit barrier after the failed batch.
	for range batchSize {
		r.Record(Event{Type: HostShareStarted, RoomID: "1234", TSMS: event.TSMS})
	}
	waitForEvents(t, db, batchSize+1, 3*flushInterval)
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := dbInt(t, db, "SELECT sum(host_starts) FROM monitor_hourly_stats"); got != batchSize {
		t.Errorf("successful events in hourly stats = %d", got)
	}
	if got := dbInt(t, db, "SELECT sum(watch_success) FROM monitor_hourly_stats"); got != 0 {
		t.Errorf("rolled-back events in hourly stats = %d", got)
	}
	if got := dbInt(t, db, "SELECT count(*) FROM monitor_events WHERE event_type = 'viewer_watch_succeeded'"); got != 0 {
		t.Errorf("rolled-back detail events = %d", got)
	}
	if got := dbInt(t, db, "SELECT sum(events_dropped) FROM monitor_hourly_stats"); got != batchSize {
		t.Fatalf("lost write count=%d", got)
	}
	if !strings.Contains(logs.String(), "Monitor could not write events") {
		t.Fatal("recorder did not log the failed write")
	}
}

func TestEventValidation(t *testing.T) {
	valid := Event{Type: DebugReportSaved, RoomID: "1234", CaptureMode: "browser", RoutePolicy: "agora-realtime", RouteKind: "agora",
		Reason: "ice-timeout_1", AttemptedRoutes: "direct,relay,sfu,agora,direct,relay,sfu,agora",
		ReportFilename: "viewer-manual-20261212T121500.123456789+0800-r1234-123456789.json.gz"}
	if !valid.valid() {
		t.Fatal("rejected a valid event")
	}
	for _, kind := range []EventType{AgoraQuotaLow, AgoraQuotaExhausted} {
		if !(Event{Type: kind}).valid() || (Event{Type: kind, RoomID: "0123"}).valid() {
			t.Errorf("invalid room validation for %s", kind)
		}
	}
	for name, invalidate := range map[string]func(*Event){
		"type":            func(e *Event) { e.Type = "unknown" },
		"room code":       func(e *Event) { e.RoomID = "0123" },
		"missing room":    func(e *Event) { e.RoomID = "" },
		"capture mode":    func(e *Event) { e.CaptureMode = "app" },
		"route policy":    func(e *Event) { e.RoutePolicy = "raw policy text" },
		"route kind":      func(e *Event) { e.RouteKind = "peer" },
		"route list":      func(e *Event) { e.AttemptedRoutes = "sfu,,relay" },
		"too many routes": func(e *Event) { e.AttemptedRoutes += ",sfu" },
		"reason text":     func(e *Event) { e.Reason = "access failed" },
		"long reason":     func(e *Event) { e.Reason = strings.Repeat("x", 49) },
		"filename":        func(e *Event) { e.ReportFilename = "../" + e.ReportFilename },
		"timestamp":       func(e *Event) { e.TSMS = -1 },
		"share ordinal":   func(e *Event) { e.ShareSeq = maxSequence + 1 },
		"viewer ordinal":  func(e *Event) { e.ViewerSeq = -1 },
		"duration":        func(e *Event) { e.DurationMS = maxDurationMS + 1 },
	} {
		event := valid
		invalidate(&event)
		if event.valid() {
			t.Errorf("accepted invalid %s", name)
		}
	}
}
