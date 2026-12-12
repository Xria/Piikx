package monitor

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/config"
)

func TestAlertRequestsAndFailureClasses(t *testing.T) {
	const token = "test-relay-bearer"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json; charset=utf-8" {
			t.Errorf("unexpected request method or content type")
		}
		switch r.URL.Path {
		case "/bark-key", "/notify/piik":
			var payload map[string]string
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			want := map[string]string{"title": "声网额度不足", "body": "时间：2026-12-12 01:00:00（UTC+8）"}
			authorization := ""
			if r.URL.Path == "/bark-key" {
				want["group"], want["level"] = "Piik", "timeSensitive"
			} else {
				want["type"] = "warning"
				authorization = "Bearer " + token
			}
			if !reflect.DeepEqual(payload, want) || r.Header.Get("Authorization") != authorization {
				t.Errorf("unexpected payload or authorization for %s: %v", r.URL.Path, payload)
			}
			if r.URL.Path == "/bark-key" {
				_, _ = w.Write([]byte(`{"code":200,"message":"success"}`))
			}
		case "/bad-request":
			w.WriteHeader(http.StatusUnauthorized)
		case "/server-error":
			w.WriteHeader(http.StatusBadGateway)
		case "/invalid":
			_, _ = w.Write([]byte(`{"code":500}`))
		case "/redirect":
			// Redirect status must not forward any notification or credentials.
			http.Redirect(w, r, "/must-not-follow", http.StatusTemporaryRedirect)
		case "/timeout":
			// Consume the request so the connection reader can observe cancellation.
			_ = json.NewDecoder(r.Body).Decode(new(map[string]string))
			<-r.Context().Done()
		case "/network":
			panic(http.ErrAbortHandler)
		default:
			t.Error("followed a redirect")
		}
	}))
	t.Cleanup(server.Close)
	a := newAlertService(Options{AlertRelayToken: token})
	t.Cleanup(a.stop)
	a.client.Transport = server.Client().Transport
	if a.client.Timeout != 5*time.Second {
		t.Fatalf("request timeout = %s", a.client.Timeout)
	}
	timestamp := time.Date(2026, 12, 11, 17, 0, 0, 0, time.UTC).UnixMilli()
	message := eventNotification(Event{Type: AgoraQuotaLow, TSMS: timestamp}, 0)
	for _, tc := range []struct{ format, path, errorClass string }{
		{"bark", "/bark-key", ""}, {"relay", "/notify/piik", ""},
		{"relay", "/bad-request", "http-4xx"}, {"bark", "/server-error", "http-5xx"},
		{"bark", "/invalid", "invalid-response"}, {"relay", "/redirect", "invalid-response"},
		{"relay", "/network", "network"}, {"relay", "/timeout", "timeout"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			if tc.path == "/timeout" {
				a.client.Timeout = 100 * time.Millisecond
			}
			target := alertTarget{MonitorAlertTarget: config.MonitorAlertTarget{Format: tc.format, URL: server.URL + tc.path}}
			if got := a.attempt(t.Context(), target, message); got != tc.errorClass {
				t.Errorf("delivery class = %q, want %q", got, tc.errorClass)
			}
		})
	}
}

func TestAlertRetryDoesNotDelayOtherTargets(t *testing.T) {
	retryStarted, continueRetries := make(chan struct{}), make(chan struct{})
	var failedCalls, successfulCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/failed-key" {
			failedCalls.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		successfulCalls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "monitor.sqlite")
	var logs bytes.Buffer
	r := testRecorder(t, Options{DatabasePath: path, RetentionDays: 90, AlertRelayToken: "relay-token", AlertTargets: []config.MonitorAlertTarget{
		{Format: "bark", URL: server.URL + "/failed-key"}, {Format: "relay", URL: server.URL + "/notify/piik"},
	}, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	var waits []time.Duration
	r.alerts.wait = func(ctx context.Context, delay time.Duration) bool {
		waits = append(waits, delay)
		if len(waits) == 1 {
			close(retryStarted)
		}
		select {
		case <-ctx.Done():
			return false
		case <-continueRetries:
			return true
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	type response struct {
		results []Delivery
		err     error
	}
	done := make(chan response, 1)
	go func() {
		result, err := r.TestAlert(ctx)
		done <- response{result, err}
	}()
	select {
	case <-retryStarted:
	case <-ctx.Done():
		t.Fatal("failed target did not enter retry")
	}
	db := readDatabase(t, path)
	waitForDeliveries(t, db, 1)
	close(continueRetries)
	result := <-done
	if result.err != nil || len(result.results) != 2 {
		t.Fatalf("test alert response = %+v", result)
	}
	if !reflect.DeepEqual(waits, []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute}) ||
		failedCalls.Load() != 4 || successfulCalls.Load() != 1 {
		t.Fatalf("retry waits = %v, calls = %d failed and %d successful", waits, failedCalls.Load(), successfulCalls.Load())
	}
	if failed, ok := result.results[0], result.results[1]; failed.Target != "bark#1" || failed.Status != "failed" ||
		failed.Attempts != 4 || failed.ErrorClass != "http-5xx" || ok.Target != "relay#1" || ok.Status != "ok" || ok.Attempts != 1 {
		t.Fatalf("delivery outcomes = %+v", result.results)
	}
	var rows string
	if err := db.QueryRow(`SELECT group_concat(target || ':' || status || ':' || alert_kind, ',') FROM
(SELECT target, status, alert_kind FROM monitor_alert_deliveries ORDER BY target)`).Scan(&rows); err != nil ||
		rows != "bark#1:failed:test,relay#1:ok:test" {
		t.Fatalf("persisted deliveries = %q, %v", rows, err)
	}
	if err := r.Close(ctx); err != nil {
		t.Fatal(err)
	}
	log := logs.String()
	if !strings.Contains(log, "target=bark#1 error_class=http-5xx") || strings.Contains(log, server.URL) ||
		strings.Contains(log, "failed-key") || strings.Contains(log, "relay-token") {
		t.Fatalf("unexpected delivery log: %s", log)
	}
}

func waitForDeliveries(t *testing.T, db *sql.DB, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := dbInt(t, db, "SELECT count(*) FROM monitor_alert_deliveries"); got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("did not persist %d deliveries", want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWriteFailureNotifiesOnceUntilRecovery(t *testing.T) {
	var count atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg map[string]string
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Error(err)
		}
		if msg["title"] != "监控不可用" {
			t.Errorf("unexpected notice %v", msg)
		}
		count.Add(1)
		_, _ = w.Write([]byte(`{"code":200}`))
	}))
	t.Cleanup(target.Close)
	path := filepath.Join(t.TempDir(), "monitor.sqlite")
	r := testRecorder(t, Options{DatabasePath: path, RetentionDays: 90, AlertTargets: []config.MonitorAlertTarget{{Format: "bark", URL: target.URL}}})
	db := readDatabase(t, path)
	dbExec(t, db, `CREATE TRIGGER reject_start BEFORE INSERT ON monitor_events
WHEN NEW.event_type='host_share_started' BEGIN SELECT RAISE(ABORT,'injected write failure'); END`)
	batch := func(kind EventType) {
		for range batchSize {
			r.Record(Event{Type: kind, RoomID: "1234", TSMS: time.Now().UnixMilli()})
		}
	}
	batch(HostShareStarted)
	batch(HostShareStarted)
	batch(HostShareStopped)
	waitForEvents(t, db, batchSize+1, 4*time.Second)
	waitForDeliveries(t, db, 1)
	batch(HostShareStarted)
	waitForDeliveries(t, db, 2)
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if count.Load() != 2 || dbInt(t, db, "SELECT sum(events_dropped) FROM monitor_hourly_stats") != 3*batchSize {
		t.Fatal("expected one notification per outage and all lost events accounted for")
	}
}

func TestQuotaNotificationsSurviveRestartAndPruning(t *testing.T) {
	var count atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg map[string]string
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Error(err)
		}
		if !strings.Contains(msg["body"], "本月已用 100.00 / 100.00 标准分钟") || msg["level"] != "timeSensitive" {
			t.Errorf("quota message: %v", msg)
		}
		count.Add(1)
		_, _ = w.Write([]byte(`{"code":200}`))
	}))
	t.Cleanup(target.Close)
	path := filepath.Join(t.TempDir(), "monitor.sqlite")
	// Delivery timestamps use the real clock. Keep them within their retention
	// window even when the simulated meter advances across a month boundary.
	now := midnight(time.Now())
	next := now.AddDate(0, 0, 1-now.Day())
	begin := next.AddDate(0, -1, 0)
	for i, at := range []time.Time{begin, begin.Add(10 * 24 * time.Hour), next} {
		r := testRecorder(t, Options{DatabasePath: path, RetentionDays: 7, Now: at.UnixMilli,
			AlertTargets: []config.MonitorAlertTarget{{Format: "bark", URL: target.URL}}})
		for _, kind := range []EventType{AgoraQuotaLow, AgoraQuotaExhausted} {
			r.Record(Event{Type: kind, TSMS: at.UnixMilli(), UsedSeconds: 6000, BudgetSeconds: 6000})
		}
		for range batchSize - 2 {
			r.Record(Event{Type: HostShareStarted, RoomID: "1234", TSMS: at.UnixMilli()})
		}
		db := readDatabase(t, path)
		if i == 1 {
			// Earlier events have already aged out. A replay must not reinsert them.
			waitForEvents(t, db, batchSize-2, 4*time.Second)
		} else {
			want := int64(2)
			if i == 2 {
				want = 4
			}
			waitForDeliveries(t, db, want)
			if got := dbInt(t, db, "SELECT count(*) FROM monitor_events WHERE used_seconds=6000 AND budget_seconds=6000"); got != 2 {
				t.Fatalf("stored quota records=%d", got)
			}
		}
		if err := r.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if got := count.Load(); got != 4 {
		t.Fatalf("quota notifications=%d", got)
	}
}

func TestAlertsCoalesceAcceptedFailures(t *testing.T) {
	requests := make(chan map[string]string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		requests <- payload
		_, _ = w.Write([]byte(`{"code":200}`))
	}))
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "monitor.sqlite")
	r := testRecorder(t, Options{DatabasePath: path, RetentionDays: 90, AlertCooldown: 300 * time.Millisecond,
		AlertTargets: []config.MonitorAlertTarget{{Format: "bark", URL: server.URL + "/device-key"}}})
	event := Event{TSMS: time.Now().UnixMilli(), Type: ViewerWatchFailed, RoomID: "1234", ViewerSeq: 1, Reason: "first-frame-timeout",
		AttemptedRoutes: "direct,relay,sfu,agora", DurationMS: 15200}
	r.Record(event)
	event.ViewerSeq = 2
	r.Record(event)
	event.ViewerSeq = 3
	r.Record(event)
	invalid := event
	invalid.RoomID = "not-a-room"
	r.Record(invalid)
	event.Type = ViewerWatchLost // Independent cooldown key.
	r.Record(event)
	host := Event{TSMS: event.TSMS, Type: HostShareFailed, RoomID: event.RoomID, Reason: "capture-denied"}
	r.Record(host)
	r.Record(host)
	var initial, lost, summary, hostInitial, hostSummary bool
	for range 5 {
		select {
		case request := <-requests:
			body := request["body"]
			switch {
			case request["title"] == "房主开播失败":
				if !strings.Contains(body, "房间 1234 · 获取画面被拒") || strings.Contains(body, "观众") || strings.Contains(body, "耗时") {
					t.Fatalf("unexpected host failure text %q", body)
				}
				if strings.Contains(body, "另有 1 次") {
					hostSummary = request["level"] == "active"
				} else {
					hostInitial = request["level"] == "timeSensitive"
				}
			case strings.Contains(body, "另有 2 次"):
				summary = request["level"] == "active" && strings.Contains(body, "第 3 位观众")
			case request["title"] == "观看中断未恢复":
				lost = request["level"] == "timeSensitive"
			case strings.Contains(body, "第 1 位观众"):
				initial = request["level"] == "timeSensitive" && strings.Contains(body, "直连 → 观众转发 → 内置 SFU → 声网")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing immediate or coalesced delivery")
		}
	}
	if !initial || !lost || !summary || !hostInitial || !hostSummary {
		t.Fatalf("initial=%t, lost=%t, summary=%t, host=%t, host summary=%t", initial, lost, summary, hostInitial, hostSummary)
	}
	waitForDeliveries(t, readDatabase(t, path), 5)
}

func TestCloseCancelsInFlightAlertWithoutBlockingEventWrites(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = json.NewDecoder(r.Body).Decode(new(map[string]string))
		close(started)
		<-r.Context().Done()
		close(canceled)
	}))
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "monitor.sqlite")
	r := testRecorder(t, Options{DatabasePath: path, RetentionDays: 90,
		AlertTargets: []config.MonitorAlertTarget{{Format: "relay", URL: server.URL + "/notify/piik"}}})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	tested := make(chan error, 1)
	go func() {
		_, err := r.TestAlert(ctx)
		tested <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("test delivery did not start")
	}
	for range batchSize {
		r.Record(Event{Type: HostShareStarted, RoomID: "1234", TSMS: time.Now().UnixMilli()})
	}
	db := readDatabase(t, path)
	waitForEvents(t, db, batchSize, 2*time.Second)
	if err := r.Close(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("close did not cancel the request")
	}
	if err := <-tested; err == nil || calls.Load() != 1 {
		t.Fatalf("closed test delivery returned %v with %d calls", err, calls.Load())
	}
	if got := dbInt(t, db, `SELECT count(*) FROM monitor_alert_deliveries WHERE status = 'failed' AND error_class = 'timeout'`); got != 1 {
		t.Fatalf("persisted canceled deliveries = %d, want 1", got)
	}
}
