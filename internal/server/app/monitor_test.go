package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/agora"
	"github.com/TNTcraftHIM/Piik/internal/server/config"
	"github.com/TNTcraftHIM/Piik/internal/server/monitor"
	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
	"github.com/TNTcraftHIM/Piik/internal/server/sfu"
)

func TestUnavailableMonitorLeavesServerReady(t *testing.T) {
	configuration := testConfig(t)
	configuration.Monitor = &config.MonitorConfig{
		DatabasePath: t.TempDir(), AccessPassword: "test-only", RetentionDays: 90,
	}
	var logs bytes.Buffer
	server := start(t, Options{Config: configuration, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	server.do(http.MethodGet, "/healthz").expect(http.StatusOK, `{"status":"ok"}`)
	if server.monitor.Load() != nil {
		t.Fatal("monitor enabled with an unusable database path")
	}
	if strings.Contains(server.do(http.MethodGet, "/api/capabilities").expectStatus(http.StatusOK).body, "shareStartFailure") {
		t.Fatal("advertised failure reports without a recorder")
	}
	if err := server.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "level=ERROR msg=\"Disabled site share monitoring") {
		t.Fatalf("missing monitor startup error: %s", logs.String())
	}
}

func TestUnavailableMonitorNotifiesWithoutBlockingServer(t *testing.T) {
	requests := make(chan map[string]string, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var message map[string]string
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
			t.Error(err)
		}
		requests <- message
		<-r.Context().Done()
	}))
	t.Cleanup(target.Close)
	configuration := testConfig(t)
	configuration.Monitor = &config.MonitorConfig{DatabasePath: t.TempDir(), AccessPassword: "test-only", RetentionDays: 90,
		AlertTargets: []config.MonitorAlertTarget{{Format: "bark", URL: target.URL + "/private-key"}}}
	server := start(t, Options{Config: configuration})
	select {
	case msg := <-requests:
		if msg["title"] != "监控不可用" || msg["level"] != "timeSensitive" || strings.Contains(msg["body"], "private-key") || strings.Contains(msg["body"], configuration.Monitor.DatabasePath) {
			t.Fatalf("unexpected notice %v", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing notification")
	}
	server.do(http.MethodGet, "/healthz").expect(http.StatusOK, `{"status":"ok"}`)
	server.do(http.MethodGet, monitorOverviewPath).expectStatus(http.StatusNotFound)
	if err := server.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestAppClosesMonitorAndPersistsQueuedEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "monitor.sqlite")
	configuration := testConfig(t)
	configuration.Monitor = &config.MonitorConfig{
		DatabasePath: path, AccessPassword: "test-only", RetentionDays: 90,
	}
	server := start(t, Options{Config: configuration})
	if server.monitor.Load() == nil {
		t.Fatal("monitor not enabled")
	}
	response := server.do(http.MethodGet, "/api/capabilities").expectStatus(http.StatusOK)
	var capabilities protocol.RuntimeCapabilities
	if err := json.Unmarshal([]byte(response.body), &capabilities); err != nil || !capabilities.ShareStartFailure {
		t.Fatal("missing share start failure capability")
	}
	created, _ := createViewerReportRoom(t, server)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	host := openViewerReportSocket(t, ctx, server, protocol.AuthenticateHostMessage{
		Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleHost,
		RoomID: created.RoomID, ClientID: "monitor-host", Token: created.HostToken, RoomOnly: true, RoomSession: true,
	})
	host.write(protocol.ShareStartFailureMessage{Type: "share-start-failure", Category: "capture-denied", CaptureMode: "browser"})
	host.write(protocol.StartSharingMessage{Type: "start-sharing", ShareGeneration: "monitor_test_share", CaptureMode: "app", RoutePolicy: protocol.DefaultRoutePolicy})
	host.read("sharing-started")
	if err := server.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var starts, failures int
	if err := db.QueryRow("SELECT sum(host_starts), sum(host_failures) FROM monitor_hourly_stats").Scan(&starts, &failures); err != nil || starts != 1 || failures != 1 {
		t.Fatalf("persisted host starts = %d, failures = %d, %v", starts, failures, err)
	}
	var mode, reason string
	if err := db.QueryRow("SELECT capture_mode, reason FROM monitor_events WHERE event_type='host_share_failed'").Scan(&mode, &reason); err != nil || mode != "browser" || reason != "capture-denied" {
		t.Fatalf("host failure = %q, %q, %v", mode, reason, err)
	}
	if err := db.QueryRow("SELECT capture_mode FROM monitor_events WHERE event_type='host_share_started'").Scan(&mode); err != nil || mode != "app" {
		t.Fatalf("host capture mode = %q, %v", mode, err)
	}
}

func TestMonitorAgoraQuotaUsesExistingMeterUpdates(t *testing.T) {
	var now atomic.Int64
	setTime := func(at time.Time) { now.Store(at.UnixNano()) }
	monthEnd := time.Date(2026, 12, 31, 15, 58, 30, 0, time.UTC)
	setTime(monthEnd)
	relay := agora.New(nil, agora.Options{
		AppID: strings.Repeat("a", 32), Certificate: strings.Repeat("b", 32),
		MonthlyMinutes: 1, UsagePath: filepath.Join(t.TempDir(), "usage.json"),
		Now: func() time.Time { return time.Unix(0, now.Load()) },
	})
	t.Cleanup(func() {
		if err := relay.Close(); err != nil {
			t.Error(err)
		}
	})
	var mu sync.Mutex
	var events []monitor.Event
	relay.SetUsageObserver(observeAgoraQuota(func(event monitor.Event) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	}))
	// The Host alone accrues one standard second per second of use.
	fence := sfu.ResourceFence{RoomID: "1234", ShareGeneration: "quota_share", PublicationGeneration: "quota_publication"}
	if _, err := relay.Host(fence, "quota-host", agora.LevelRealtime); err != nil {
		t.Fatal(err)
	}
	sample := func(at time.Time) {
		setTime(at)
		relay.Usage("")
		relay.Exhausted()
	}
	sample(monthEnd.Add(54 * time.Second))
	mu.Lock()
	atThreshold := len(events)
	mu.Unlock()
	if atThreshold != 0 {
		t.Fatal("quota warning fired at exactly 90 percent")
	}
	firstLow, firstSpent := monthEnd.Add(55*time.Second), monthEnd.Add(60*time.Second)
	sample(firstLow)
	sample(firstLow.Add(time.Second))
	sample(firstSpent)
	sample(firstSpent.Add(time.Second))
	nextMonth := time.Date(2026, 12, 31, 16, 0, 0, 0, time.UTC)
	secondLow, secondSpent := nextMonth.Add(55*time.Second), nextMonth.Add(60*time.Second)
	sample(secondLow)
	sample(secondSpent)
	want := []monitor.Event{
		{Type: monitor.AgoraQuotaLow, TSMS: firstLow.UnixMilli(), UsedSeconds: 55, BudgetSeconds: 60},
		{Type: monitor.AgoraQuotaExhausted, TSMS: firstSpent.UnixMilli(), UsedSeconds: 60, BudgetSeconds: 60},
		{Type: monitor.AgoraQuotaLow, TSMS: secondLow.UnixMilli(), UsedSeconds: 55, BudgetSeconds: 60},
		{Type: monitor.AgoraQuotaExhausted, TSMS: secondSpent.UnixMilli(), UsedSeconds: 60, BudgetSeconds: 60},
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(events, want) {
		t.Fatalf("quota monitor events = %+v, want %+v", events, want)
	}
}
