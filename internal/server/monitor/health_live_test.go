package monitor

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/config"
)

type healthNotice struct{ Title, Body, Type string }

func probeAlerts(t *testing.T, now *atomic.Int64) (Options, <-chan healthNotice) {
	t.Helper()
	messages := make(chan healthNotice, 32)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var msg healthNotice
		if err := json.NewDecoder(req.Body).Decode(&msg); err != nil {
			t.Error(err)
		}
		messages <- msg
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(target.Close)
	return Options{
		DatabasePath: filepath.Join(t.TempDir(), "monitor.sqlite"), RetentionDays: 7,
		HostProbe: true, ExternalProbe: true, Now: now.Load,
		AlertTargets:    []config.MonitorAlertTarget{{Format: "relay", URL: target.URL}},
		AlertRelayToken: "fake-relay", AlertCooldown: time.Hour,
	}, messages
}

// All sends for a committed batch have been admitted before acknowledgement.
// These fixtures have no digest worker or delayed cooldown windows.
func expectHealthNotice(t *testing.T, r *Recorder, messages <-chan healthNotice, title string, body ...string) {
	t.Helper()
	r.alerts.workers.Wait()
	select {
	case msg := <-messages:
		if msg.Title != title || !strings.Contains(msg.Body, "UTC+8") {
			t.Fatalf("got %q, want %q with local time", msg.Title, title)
		}
		for _, part := range body {
			if !strings.Contains(msg.Body, part) {
				t.Fatalf("message %q missing %q", msg.Body, part)
			}
		}
	default:
		if title != "" {
			t.Fatalf("missing notification %q", title)
		}
	}
	if len(messages) != 0 {
		t.Fatalf("unexpected extra notification after %q", title)
	}
}

func TestHealthLiveDuringCatchUp(t *testing.T) {
	start := time.Date(2026, 12, 11, 12, 0, 5, 0, time.UTC).UnixMilli()
	var now atomic.Int64
	now.Store(start)
	options, messages := probeAlerts(t, &now)
	r := testRecorder(t, options)
	db := r.store.read
	for i, status := range []string{"fail", "fail", "ok", "ok"} {
		at := start + int64(60+i)*minuteMS
		now.Store(at)
		var samples []string
		for j, historical := range []string{"fail", "fail", "ok", "ok"} {
			samples = append(samples, sampleAt(start+int64(i*4+j)*minuteMS, result("server", historical)))
		}
		samples = append(samples, sampleAt(at, result("apache", status)))
		if got := ingest(t, r, HostProbe, true, 4, samples...); got != minuteOf(start)+int64(i*4+3)*minuteMS {
			t.Fatal("uncommitted live minute advanced history")
		}
		switch i {
		case 1:
			expectHealthNotice(t, r, messages, "Apache 转发故障", "主机看门狗", "test_fail")
		case 3:
			expectHealthNotice(t, r, messages, "Apache 转发恢复正常", "2 分 0 秒")
		default:
			expectHealthNotice(t, r, messages, "")
		}
		// A lost acknowledgement must not contribute to either streak.
		now.Add(10_000)
		ingest(t, r, HostProbe, true, 4, samples...)
		expectHealthNotice(t, r, messages, "")
		if dbInt(t, db, "SELECT live_received_ms FROM monitor_health_probes WHERE probe='host'") != at {
			t.Fatal("duplicate live sample refreshed heartbeat")
		}
	}
	ingest(t, r, HostProbe, false, 2, sampleAt(start+16*minuteMS, result("apache", "fail")), sampleAt(start+17*minuteMS, result("apache", "fail")))
	expectHealthNotice(t, r, messages, "")
	if latest := r.latest[HostProbe]; latest.collectedAt != start+63*minuteMS || latest.checks["apache"].Status != "ok" ||
		latest.checks["apache"].statusStart != start+62*minuteMS {
		t.Fatal("history overwrote current results")
	}
	if dbInt(t, db, "SELECT count(*) FROM monitor_health_incidents WHERE check_name='server' AND end_ms-start_ms=120000") != 4 ||
		dbInt(t, db, "SELECT count(*) FROM monitor_alert_deliveries WHERE alert_kind IN ('health_fail','health_recovered') AND status='ok'") != 2 {
		t.Fatal("expected historical incidents and only live delivery records")
	}
}

func TestHealthLiveThresholdsRestartAndDailyWarning(t *testing.T) {
	start := time.Date(2026, 12, 11, 15, 49, 0, 0, time.UTC).UnixMilli()
	var now atomic.Int64
	now.Store(start)
	options, messages := probeAlerts(t, &now)
	r := testRecorder(t, options)
	send := func(i int, probe Probe, name, status, title string) {
		t.Helper()
		at := start + int64(i)*minuteMS
		now.Store(at)
		ingest(t, r, probe, true, 1, sampleAt(at, result(name, status)))
		expectHealthNotice(t, r, messages, title)
	}
	send(0, HostProbe, "disk", "warn", "")
	send(1, HostProbe, "disk", "warn", "磁盘警告")
	send(2, HostProbe, "disk", "fail", "")
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	r = testRecorder(t, options)
	if len(r.latest) != 0 {
		t.Fatal("restarted with cached latest values")
	}
	send(3, HostProbe, "disk", "fail", "磁盘故障")
	send(4, HostProbe, "disk", "ok", "")
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	r = testRecorder(t, options)
	send(5, HostProbe, "disk", "ok", "磁盘恢复正常")
	send(6, HostProbe, "disk", "warn", "")
	send(7, HostProbe, "disk", "warn", "")
	send(8, HostProbe, "disk", "ok", "")
	send(9, HostProbe, "disk", "ok", "")
	send(10, HostProbe, "disk", "warn", "")
	send(11, HostProbe, "disk", "warn", "磁盘警告") // UTC+8 midnight
	send(12, ExternalProbe, "stun_public", "fail", "")
	send(14, ExternalProbe, "stun_public", "fail", "")
	send(15, ExternalProbe, "stun_public", "fail", "")
	send(16, ExternalProbe, "stun_public", "fail", "公网 STUN故障")
	send(17, ExternalProbe, "stun_public", "ok", "")
	send(18, ExternalProbe, "stun_public", "ok", "公网 STUN恢复正常")
	send(19, ExternalProbe, "https", "fail", "")
	send(20, ExternalProbe, "https", "fail", "")
	send(21, ExternalProbe, "https", "fail", "")
	send(22, ExternalProbe, "https", "ok", "")
	send(23, ExternalProbe, "https", "ok", "")
	send(24, ExternalProbe, "https", "warn", "")
	send(25, ExternalProbe, "https", "warn", "")
	send(26, ExternalProbe, "https", "warn", "外部 HTTPS警告")
	if dbInt(t, r.store.read, `SELECT count(*) FROM monitor_health_incidents WHERE check_name='https' AND level='fail'
AND start_ms=? AND end_ms=?`, start+19*minuteMS, start+22*minuteMS) != 1 {
		t.Fatal("Tokyo-owned notification suppressed HTTPS history")
	}
}

func TestHealthSilenceSurvivesBackfillAndRestart(t *testing.T) {
	start := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC).UnixMilli()
	var now atomic.Int64
	now.Store(start)
	options, messages := probeAlerts(t, &now)
	r := testRecorder(t, options)
	check := func(offset int64, title string, parts ...string) {
		t.Helper()
		now.Store(start + offset)
		if err := r.checkStale(now.Load()); err != nil {
			t.Fatal(err)
		}
		expectHealthNotice(t, r, messages, title, parts...)
	}
	check(5*minuteMS, "")
	ingest(t, r, HostProbe, false, 1, sampleAt(start, result("server", "ok")))
	ingest(t, r, HostProbe, true, 1, sampleAt(start+minuteMS, result("server", "ok")))      // too old
	ingest(t, r, ExternalProbe, true, 1, sampleAt(start+6*minuteMS, result("https", "ok"))) // future
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	r = testRecorder(t, options)
	check(5*minuteMS+1, "主机看门狗停止上报")
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	r = testRecorder(t, options)
	check(10*minuteMS, "")
	check(10*minuteMS+1, "外部探测中断", "东京服务器或跨境链路")
	check(11*minuteMS, "")
	ingest(t, r, HostProbe, true, 1, sampleAt(now.Load()-2*minuteMS, result("server", "ok")))
	expectHealthNotice(t, r, messages, "主机看门狗恢复上报", "11 分 0 秒")
	check(16*minuteMS, "")
	check(16*minuteMS+1, "主机看门狗停止上报")
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	options.HostProbe = false
	r = testRecorder(t, options)
	check(25*minuteMS, "")
	if dbInt(t, r.store.read, "SELECT count(*) FROM monitor_health_state WHERE probe='host'") != 0 ||
		dbInt(t, r.store.read, "SELECT sum(ok) FROM monitor_health_hourly WHERE probe='host'") != 3 {
		t.Fatal("disable should discard progress and keep history")
	}
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	options.HostProbe = true
	r = testRecorder(t, options)
	check(26*minuteMS, "")
	if dbInt(t, r.store.read, "SELECT accepted_ms FROM monitor_health_probes WHERE probe='host'") != start+24*minuteMS {
		t.Fatal("re-enabling did not start a new watermark")
	}
}

func TestHealthTransactionRollsBackLatestHistoryAndAlerts(t *testing.T) {
	var now atomic.Int64
	start := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC).UnixMilli()
	now.Store(start)
	options, messages := probeAlerts(t, &now)
	r := testRecorder(t, options)
	ingest(t, r, HostProbe, true, 1, sampleAt(start, result("disk", "fail")))
	dbExec(t, r.store.db, `CREATE TRIGGER reject_progress BEFORE UPDATE ON monitor_health_probes
BEGIN SELECT RAISE(ABORT, 'test rollback'); END`)
	now.Add(minuteMS)
	batch := healthBody(true, 1, sampleAt(now.Load(), result("disk", "fail")))
	if _, err := r.IngestHealth(t.Context(), HostProbe, batch); err == nil {
		t.Fatal("write failure acknowledged")
	}
	expectHealthNotice(t, r, messages, "")
	db := r.store.read
	if dbInt(t, db, "SELECT sum(fail) FROM monitor_health_hourly") != 1 ||
		dbInt(t, db, "SELECT count(*) FROM monitor_health_incidents") != 0 || r.latest[HostProbe].collectedAt != start ||
		dbInt(t, db, "SELECT accepted_ms FROM monitor_health_probes WHERE probe='host'") != start {
		t.Fatal("partial write escaped transaction")
	}
	dbExec(t, r.store.db, "DROP TRIGGER reject_progress")
	if _, err := r.IngestHealth(t.Context(), HostProbe, batch); err != nil {
		t.Fatal(err)
	}
	expectHealthNotice(t, r, messages, "磁盘故障")
}
