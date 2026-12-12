package monitor

import (
	"path/filepath"
	"strings"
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
	message, err := s.digest(t.Context(), at)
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
	noShare, err := s.digest(t.Context(), at.Add(24*time.Hour))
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
			{Type: ViewerWatchSucceeded, RoomID: "1234", TSMS: end - 1},
			{Type: ViewerWatchLost, RoomID: "1234", TSMS: end},
		}, 2, end-1)
		if err != nil {
			t.Fatal(err)
		}
		first, err := s.digest(t.Context(), at)
		if err != nil || !strings.Contains(first.body, "分享场次：0") || !strings.Contains(first.body, "成功 1 次，失败 1 次") || !strings.Contains(first.body, "丢弃事件：2 条") || strings.Contains(first.body, "观看中断未恢复") {
			t.Fatalf("cutoff %d: %+v %v", minute, first, err)
		}
		second, err := s.digest(t.Context(), at.Add(24*time.Hour))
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
	next, err := s.digest(t.Context(), at.Add(24*time.Hour))
	if err != nil || !strings.Contains(next.body, "分享场次：1") || !strings.Contains(next.body, "未恢复 1 次") {
		t.Fatalf("late share %+v, %v", next, err)
	}
	if err := s.writeDelivery(Delivery{TimestampMS: at.Add(-time.Hour).UnixMilli(), Status: "failed"}, ts); err != nil {
		t.Fatal(err)
	}
	idle, err := s.digest(t.Context(), at)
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
