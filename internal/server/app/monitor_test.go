package app

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"net/http"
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
	if err := server.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "level=ERROR msg=\"Disabled site share monitoring") {
		t.Fatalf("missing monitor startup error: %s", logs.String())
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
	created, _ := createViewerReportRoom(t, server)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	openViewerReportSocket(t, ctx, server, protocol.AuthenticateHostMessage{
		Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleHost,
		RoomID: created.RoomID, ClientID: "monitor-host", Token: created.HostToken,
	})
	if err := server.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow("SELECT host_starts FROM monitor_hourly_stats").Scan(&count); err != nil || count != 1 {
		t.Fatalf("persisted host starts = %d, %v", count, err)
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
		{Type: monitor.AgoraQuotaLow, TSMS: firstLow.UnixMilli()},
		{Type: monitor.AgoraQuotaExhausted, TSMS: firstSpent.UnixMilli()},
		{Type: monitor.AgoraQuotaLow, TSMS: secondLow.UnixMilli()},
		{Type: monitor.AgoraQuotaExhausted, TSMS: secondSpent.UnixMilli()},
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(events, want) {
		t.Fatalf("quota monitor events = %+v, want %+v", events, want)
	}
}
