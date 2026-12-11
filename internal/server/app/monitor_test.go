package app

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/config"
	"github.com/TNTcraftHIM/Piik/internal/server/monitor"
)

func TestUnavailableMonitorLeavesServerReady(t *testing.T) {
	configuration := testConfig(t)
	configuration.Monitor = &config.MonitorConfig{
		DatabasePath: t.TempDir(), AccessPassword: "test-only", RetentionDays: 90,
	}
	var logs bytes.Buffer
	server := start(t, Options{Config: configuration, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	server.do(http.MethodGet, "/healthz").expect(http.StatusOK, `{"status":"ok"}`)
	if server.monitor != nil {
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
	if server.monitor == nil {
		t.Fatal("monitor not enabled")
	}
	server.monitor.Record(monitor.Event{Type: monitor.HostShareStarted, RoomID: "1234", TSMS: time.Now().UnixMilli()})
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
