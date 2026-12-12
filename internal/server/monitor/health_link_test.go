package monitor

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPortFailuresAreIndependent(t *testing.T) {
	var now atomic.Int64
	base := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC).UnixMilli()
	now.Store(base)
	options, messages := probeAlerts(t, &now)
	r := testRecorder(t, options)
	send := func(i, down int, title string) {
		t.Helper()
		now.Store(base + int64(i)*minuteMS)
		var checks []string
		for port := 3478; port <= 3480; port++ {
			check := fmt.Sprintf(`{"name":"stun_%d","attempts":1,"status":"ok"}`, port)
			if port == down {
				check = fmt.Sprintf(`{"name":"stun_%d","attempts":5,"status":"fail","reason":"no_response"}`, port)
			}
			checks = append(checks, check)
		}
		ingest(t, r, ExternalProbe, true, 1, sampleAt(now.Load(), checks...))
		expectHealthNotice(t, r, messages, title)
	}
	send(0, 3479, "")
	send(1, 3480, "")
	send(2, 3478, "东京跨境线路质量下降")
	if dbInt(t, r.store.read, "SELECT count(*) FROM monitor_health_incidents WHERE level='fail'") != 0 {
		t.Fatal("mixed ports produced an outage")
	}
	send(3, 0, "")
	send(4, 0, "")
	send(5, 3479, "")
	send(6, 3479, "")
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	r = testRecorder(t, options)
	send(7, 3479, "公网 STUN 3479故障")
	send(8, 0, "")
	send(9, 3480, "公网 STUN 3479恢复正常")
	if dbInt(t, r.store.read, "SELECT count(*) FROM monitor_health_incidents WHERE check_name='stun_3479' AND start_ms=? AND end_ms=?", base+5*minuteMS, base+8*minuteMS) != 1 {
		t.Fatal("wrong outage interval")
	}
	send(10, 3478, "")
	send(11, 3479, "") // same-day quality warning already delivered
}

func TestLinkCountersOnlyCountAcknowledgedAttempts(t *testing.T) {
	var now atomic.Int64
	base := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC).UnixMilli()
	now.Store(base)
	options, messages := probeAlerts(t, &now)
	r := testRecorder(t, options)
	// The old aggregate stays in history. It supplies no retry evidence.
	ingest(t, r, ExternalProbe, false, 1, sampleAt(base, result("stun_public", "ok")))
	const recovered = `{"name":"https","status":"warn","reason":"retry_ok","attempts":2,"durationMs":10400}`
	const failed = `{"name":"https","status":"fail","reason":"timeout","attempts":2}`
	const ok = `{"name":"https","status":"ok","attempts":1}`
	const httpError = `{"name":"https","status":"fail","reason":"http_503","attempts":1}`
	const port = `{"name":"stun_3478","status":"ok","attempts":4}`
	now.Store(base + 4*minuteMS)
	samples := []string{sampleAt(base+minuteMS, failed), sampleAt(base+2*minuteMS, httpError), sampleAt(base+3*minuteMS, ok),
		strings.Replace(sampleAt(now.Load(), recovered, port), `"checks"`, `"previousReportOK":false,"checks"`, 1)}
	for range 2 {
		ingest(t, r, ExternalProbe, true, 4, samples...)
	}
	expectHealthNotice(t, r, messages, "")
	w := Window{StartMS: base, EndMS: now.Load() + 1}
	view, err := r.HealthOverview(t.Context(), w)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Link) != 3 || view.Link[0] != (LinkCounters{"https", 4, 3, 2, 1, 2}) || view.Link[1] != (LinkCounters{"report", 1, 1, 0, 0, 0}) ||
		view.Link[2] != (LinkCounters{"stun_3478", 1, 1, 1, 1, 3}) {
		t.Fatalf("counters: %+v", view.Link)
	}
	if *view.Probes[ExternalProbe].Availability != 0.5 {
		t.Fatal("successful retry must count as available")
	}
	var digest strings.Builder
	writeLinkDigest(&digest, view.Link)
	if !strings.Contains(digest.String(), "重试成功 50.0%（1/2）") {
		t.Fatal(digest.String())
	}
	latest := r.latest[ExternalProbe].checks
	if latest["https"].Status != "ok" || latest["link"].Status != "warn" {
		t.Fatal("mixed up reachable site and poor path")
	}
	for _, bad := range []string{
		`{"name":"https","status":"ok","attempts":3}`,
		`{"name":"link","status":"ok"}`,
		`{"name":"stun_3479","status":"fail","reason":"timeout","attempts":1}`,
		`{"name":"stun_3481","status":"ok","attempts":1}`,
		`{"name":"cert_external","status":"ok","attempts":1}`,
		port + "," + result("stun_public", "ok"),
	} {
		if _, err := parseHealthSample(ExternalProbe, []byte(sampleAt(base, bad))); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
