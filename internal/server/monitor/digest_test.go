package monitor

import (
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDigestUsesLast24HoursAndLimitsFailureDetails(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), "monitor.sqlite"))
	at := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC) // 23:00 in UTC+8.
	ts := at.Add(-time.Hour).UnixMilli()
	events := []Event{
		{TSMS: ts, Type: HostShareStarted, RoomID: "1234"},
		{TSMS: ts, Type: ViewerAbandoned, RoomID: "1234"},
		{TSMS: ts, Type: ViewerWatchInterrupted, RoomID: "1234"},
		{TSMS: ts, Type: ViewerWatchInterrupted, RoomID: "1234"},
		{TSMS: ts, Type: ViewerWatchRecovered, RoomID: "1234"},
		{TSMS: ts, Type: ViewerWatchLost, RoomID: "1234"},
		{TSMS: ts, Type: DebugReportSaved, RoomID: "1234", ReportFilename: "viewer-manual-20261212T220000.123456789+0800-r1234-123456789.json.gz"},
		{TSMS: ts - int64((24 * time.Hour).Milliseconds()), Type: HostShareStarted, RoomID: "1234"},
	}
	for _, duration := range []int64{300, 800, 1200, 3500, 65000} {
		events = append(events, Event{TSMS: ts, Type: ViewerWatchSucceeded, RoomID: "1234", RouteKind: "direct", DurationMS: duration})
	}
	for i := range 12 {
		events = append(events, Event{TSMS: ts + int64(i), Type: ViewerWatchFailed, RoomID: "1234", ViewerSeq: 1,
			Reason: "first-frame-timeout", AttemptedRoutes: "direct,sfu", DurationMS: 1000})
	}
	if _, err := s.write(events, 3, ts); err != nil {
		t.Fatal(err)
	}
	for _, result := range []Delivery{
		{TimestampMS: ts, Target: "relay#1", AlertKind: "test", Status: "failed", Attempts: 4, ErrorClass: "http-5xx"},
		{TimestampMS: ts, Target: "bark#1", AlertKind: "test", Status: "ok", Attempts: 1},
		{TimestampMS: ts - (31 * 24 * time.Hour).Milliseconds(), Target: "bark#1", AlertKind: "test", Status: "failed", Attempts: 4, ErrorClass: "network"},
	} {
		if err := s.writeDelivery(result, ts); err != nil {
			t.Fatal(err)
		}
	}
	r := &Recorder{store: s}
	message, err := r.digest(t.Context(), at)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"23:00:00（UTC+8）", "分享场次：1", "成功 5 次，失败 12 次，放弃 1 次", "29.4%（17 个样本）",
		"首帧约中位数：2.0 秒", "中断：2 次，已恢复 1 次，未恢复 1 次", "丢弃事件：3 条，投递失败：1 次"} {
		if !strings.Contains(message.body, part) {
			t.Errorf("digest missing %q: %s", part, message.body)
		}
	}
	if got := strings.Count(message.body, "原因：first-frame-timeout"); got != 10 || strings.Contains(message.body, ".json.gz") {
		t.Fatalf("unexpected failure details: %s", message.body)
	}
	if message.level != "active" || message.relayType != "info" {
		t.Fatalf("digest push options = %+v", message)
	}
	if err := s.prune(at.UnixMilli(), 90); err != nil {
		t.Fatal(err)
	}
	if got := dbInt(t, s.db, "SELECT count(*) FROM monitor_alert_deliveries"); got != 2 {
		t.Fatalf("delivery retention left %d rows, want 2", got)
	}
	noShare, err := r.digest(t.Context(), at.Add(24*time.Hour))
	if err != nil || noShare.body != "过去 24 小时没有分享" {
		t.Fatalf("empty digest = %q, %v", noShare.body, err)
	}
}

func TestDigestCutoffsAndCarryover(t *testing.T) {
	for _, minute := range []int{0, 17} {
		s := testStore(t, filepath.Join(t.TempDir(), "monitor.sqlite"))
		at := time.Date(2026, 12, 12, 16, minute, 0, 0, time.UTC) // Midnight or 00:17 in UTC+8.
		start, end := at.Add(-24*time.Hour).UnixMilli(), at.UnixMilli()
		_, err := s.write([]Event{
			{Type: HostShareStarted, RoomID: "1234", TSMS: start - 1},
			{Type: ViewerWatchFailed, RoomID: "1234", TSMS: start},
			{Type: HostShareFailed, RoomID: "1234", TSMS: start, Reason: "app-refused"},
			{Type: ViewerWatchSucceeded, RoomID: "1234", TSMS: end - 1},
			{Type: ViewerWatchLost, RoomID: "1234", TSMS: end},
		}, 2, end-1)
		if err != nil {
			t.Fatal(err)
		}
		r := &Recorder{store: s}
		first, err := r.digest(t.Context(), at)
		if !strings.Contains(first.body, "开播失败：1 次") || !strings.Contains(first.body, "App 拒绝了请求") {
			t.Fatalf("missing host failure at cutoff %d: %s", minute, first.body)
		}
		if err != nil || !strings.Contains(first.body, "分享场次：0") || !strings.Contains(first.body, "成功 1 次，失败 1 次") || !strings.Contains(first.body, "丢弃事件：2 条") || strings.Contains(first.body, "观看中断未恢复") {
			t.Fatalf("cutoff %d: %+v %v", minute, first, err)
		}
		second, err := r.digest(t.Context(), at.Add(24*time.Hour))
		if err != nil || !strings.Contains(second.body, "观看中断未恢复") || !strings.Contains(second.body, "丢弃事件：0 条") || !strings.Contains(second.body, "0 个样本") {
			t.Fatalf("carryover %d: %+v %v", minute, second, err)
		}
	}
}

func TestDigestAfterEveningCutoffAndDeliveryOnly(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), "monitor.sqlite"))
	at := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	ts := at.Add(20 * time.Minute).UnixMilli()
	if _, err := s.write([]Event{{Type: HostShareStarted, RoomID: "1234", TSMS: ts}, {Type: ViewerWatchLost, RoomID: "1234", TSMS: ts + 3600000}}, 0, ts); err != nil {
		t.Fatal(err)
	}
	r := &Recorder{store: s}
	next, err := r.digest(t.Context(), at.Add(24*time.Hour))
	if err != nil || !strings.Contains(next.body, "分享场次：1") || !strings.Contains(next.body, "未恢复 1 次") {
		t.Fatalf("late share %+v, %v", next, err)
	}
	if err := s.writeDelivery(Delivery{TimestampMS: at.Add(-time.Hour).UnixMilli(), Status: "failed"}, ts); err != nil {
		t.Fatal(err)
	}
	idle, err := r.digest(t.Context(), at)
	if err != nil || !strings.Contains(idle.body, "投递失败：1 次") {
		t.Fatalf("delivery-only day %+v, %v", idle, err)
	}
}

func TestNextDigestSkipsPastSchedule(t *testing.T) {
	at := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ now, want time.Time }{
		{at.Add(-time.Minute), at},
		{at, at.Add(24 * time.Hour)},
		{at.Add(time.Minute), at.Add(24 * time.Hour)},
	} {
		if got := nextDigest(tc.now, 23*time.Hour); !got.Equal(tc.want) {
			t.Errorf("nextDigest(%s) = %s, want %s", tc.now, got, tc.want)
		}
	}
}

func TestHealthDigestWithoutShares(t *testing.T) {
	at := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	start, end := at.Add(-24*time.Hour).UnixMilli(), at.UnixMilli()
	var now atomic.Int64
	now.Store(start - minuteMS)
	options := Options{DatabasePath: filepath.Join(t.TempDir(), "monitor.sqlite"), RetentionDays: 7,
		Now: now.Load, HostProbe: true, ExternalProbe: true}
	r := testRecorder(t, options)
	now.Store(end)
	history := []string{
		sampleAt(start-minuteMS, result("server", "fail")),
		sampleAt(start, result("server", "ok"), `{"name":"disk","status":"ok","value":70}`),
		sampleAt(start+60*minuteMS, result("server", "warn"), `{"name":"disk","status":"ok","value":40}`),
		sampleAt(end-minuteMS, result("server", "fail"), `{"name":"disk","status":"ok","value":51.2}`,
			`{"name":"cert_file","status":"ok","value":3.9}`),
		sampleAt(end, result("server", "ok"), `{"name":"disk","status":"ok","value":60}`),
	}
	ingest(t, r, HostProbe, true, 5, history...)
	ingest(t, r, HostProbe, true, 5, history...) // An acknowledgement was lost.
	dbExec(t, r.store.db, `INSERT INTO monitor_health_incidents(probe,check_name,level,reason,start_ms,end_ms) VALUES
('host','disk','fail','full',?,?), ('host','memory','warn','low',?,?),
('host','apache','fail','down',?,?), ('host','container','fail','down',?,NULL),
('external','stun_public','fail','down',?,NULL)`,
		start-minuteMS, start+3*minuteMS, end-minuteMS, end+minuteMS,
		start-minuteMS, start, end, end-7*minuteMS)
	check := func(parts ...string) string {
		t.Helper()
		message, err := r.digest(t.Context(), at)
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range parts {
			if !strings.Contains(message.body, part) {
				t.Errorf("missing %q in %q", part, message.body)
			}
		}
		return message.body
	}
	check("过去 24 小时没有分享", "站点健康（UTC+8）", "主机 Server 66.67%（2/3）", "证书余 3.9 天",
		"磁盘 51.2%", "缺测 1437 分钟", "外部 HTTPS 暂无样本 · 历史待补录", "故障 2 次，共 10 分 0 秒 · 警告 1 次")

	// The live measurement is useful but has not joined historical availability.
	ingest(t, r, ExternalProbe, true, 4,
		sampleAt(start, result("https", "ok")), sampleAt(start+minuteMS, result("https", "warn")),
		sampleAt(start+3*minuteMS, result("https", "fail")), sampleAt(start+4*minuteMS, result("https", "ok")),
		sampleAt(end-minuteMS, result("https", "fail"), `{"name":"cert_external","status":"ok","value":4.1}`))
	check("外部 HTTPS 75.00%（3/4） · 证书余 4.1 天", "历史截至 12-11 23:04 · 缺测 1 分钟")
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	options.ExternalProbe = false
	r = testRecorder(t, options)
	body := check("主机 Server 66.67%（2/3）", "磁盘 51.2%", "故障 1 次，共 3 分 0 秒 · 警告 1 次")
	if strings.Contains(body, "外部") {
		t.Fatal("disabled probe appeared in digest")
	}
}

func TestHealthDigestWholeHoursAndLiveReadings(t *testing.T) {
	at := time.Date(2026, 12, 12, 15, 17, 0, 0, time.UTC)
	start, end := at.Add(-24*time.Hour).UnixMilli(), at.UnixMilli()
	var now atomic.Int64
	now.Store(start)
	options := Options{DatabasePath: filepath.Join(t.TempDir(), "monitor.sqlite"), RetentionDays: 7,
		Now: now.Load, HostProbe: true}
	r := testRecorder(t, options)
	now.Store(end)
	// Skip both partial hours. The newest complete hour has two readings.
	ingest(t, r, HostProbe, true, 5,
		sampleAt(start, result("server", "fail")),
		sampleAt(start+43*minuteMS, result("server", "warn"), `{"name":"disk","status":"ok","value":90}`,
			`{"name":"cert_file","status":"ok","value":1}`),
		sampleAt(end-19*minuteMS, result("server", "ok"), `{"name":"disk","status":"ok","value":70}`,
			`{"name":"cert_file","status":"ok","value":5.1}`),
		sampleAt(end-18*minuteMS, result("server", "fail"), `{"name":"disk","status":"ok","value":60}`,
			`{"name":"cert_file","status":"ok","value":6.1}`),
		sampleAt(end-minuteMS, result("server", "ok"), `{"name":"disk","status":"ok","value":50}`,
			`{"name":"cert_file","status":"ok","value":7.1}`))
	check := func(readings string) {
		t.Helper()
		message, err := r.digest(t.Context(), at)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(message.body, "站点健康（UTC+8，可用率 12-12 00:00 至 12-12 23:00）") ||
			!strings.Contains(message.body, "主机 Server 66.67%（2/3） · "+readings+" · 缺测 1377 分钟") {
			t.Fatalf("unexpected summary %q", message.body)
		}
	}
	check("证书余 7.1 天 · 磁盘 50.0%")
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	r = testRecorder(t, options)
	check("证书余 5.1 天 · 磁盘 70.0%")
}

func TestDigestExternalOnlyWithSharing(t *testing.T) {
	at := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	var now atomic.Int64
	now.Store(at.Add(-2 * time.Minute).UnixMilli())
	r := testRecorder(t, Options{DatabasePath: filepath.Join(t.TempDir(), "monitor.sqlite"), RetentionDays: 7,
		Now: now.Load, ExternalProbe: true})
	if _, err := r.store.write([]Event{{Type: HostShareStarted, RoomID: "1234", TSMS: now.Load()}}, 0, now.Load()); err != nil {
		t.Fatal(err)
	}
	now.Add(minuteMS)
	ingest(t, r, ExternalProbe, true, 2, sampleAt(now.Load()-minuteMS, result("https", "warn")),
		sampleAt(now.Load(), result("https", "ok"), `{"name":"cert_external","status":"ok","value":5.2}`))
	message, err := r.digest(t.Context(), at)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(message.body, "新开分享场次：1") ||
		!strings.Contains(message.body, "外部 HTTPS 100.00%（2/2） · 证书余 5.2 天 · 自 12-12 22:58 启用") ||
		strings.Contains(message.body, "主机") || strings.Contains(message.body, "磁盘") || strings.Contains(message.body, "缺测") {
		t.Fatalf("unexpected external-only summary %q", message.body)
	}
}
