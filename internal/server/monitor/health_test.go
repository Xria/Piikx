package monitor

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func healthBody(live bool, count int, samples ...string) []byte {
	return fmt.Appendf(nil, `{"live":%t,"commitCount":%d,"samples":[%s]}`, live, count, strings.Join(samples, ","))
}

func sampleAt(at int64, checks ...string) string {
	return fmt.Sprintf(`{"collectedAt":%d,"checks":[%s]}`, at, strings.Join(checks, ","))
}

func result(name, status string) string {
	reason := ""
	if status != "ok" {
		reason = `,"reason":"test_` + status + `"`
	}
	return fmt.Sprintf(`{"name":"%s","status":"%s"%s}`, name, status, reason)
}

func TestHealthBatchRules(t *testing.T) {
	now := time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC).UnixMilli()
	var samples []string
	for i := int64(4); i >= 0; i-- {
		samples = append(samples, sampleAt(now-i*minuteMS, result("server", "ok")))
	}
	for _, live := range []bool{false, true} {
		for n := 1; n <= 5; n++ {
			for count := 0; count <= 6; count++ {
				_, err := parseHealthBatch(HostProbe, healthBody(live, count, samples[:n]...), now)
				valid := count == n || (live && n == 5 && count == 4)
				if valid != (err == nil) {
					t.Errorf("live=%v, samples=%d, commitCount=%d: %v", live, n, count, err)
				}
			}
		}
	}
	for _, body := range [][]byte{
		healthBody(true, 0), healthBody(false, 6, append(samples, sampleAt(now+minuteMS))...),
		healthBody(true, 1, `{"collectedAt":1}`), healthBody(true, 1, `{"checks":[]}`),
		healthBody(false, 1, sampleAt(now, result("https", "ok"))),
		healthBody(false, 1, sampleAt(now, result("server", "ok"), result("server", "fail"))),
		healthBody(true, 1, strings.Replace(samples[4], "checks", `image":"bad tag","checks`, 1)),
		healthBody(true, 1, strings.Replace(samples[4], "checks", `image":"`+strings.Repeat("a", 129)+`","checks`, 1)),
		healthBody(true, 1, strings.Replace(samples[4], "checks", `extra":0,"checks`, 1)),
		[]byte(`{"commitCount":1,"samples":[` + samples[4] + `]}`),
		append(healthBody(true, 1, samples[4]), []byte(" {}")...),
	} {
		if _, err := parseHealthBatch(HostProbe, body, now); !errors.Is(err, ErrHealthBatch) {
			t.Errorf("invalid batch: got %v", err)
		}
	}
	for _, fields := range []string{
		`"status":"fail"`, `"status":"warn","reason":""`, `"status":"warn","reason":"bad reason"`,
		`"status":"ok","reason":""`, `"status":"ok","reason":null`, `"status":"unknown"`,
		`"status":"ok","durationMs":-1`, `"status":"ok","durationMs":60001`, `"status":"ok","durationMs":1.5`,
		`"status":"ok","value":1e400`, `"status":"ok","value":null`, `"status":"ok","message":"free"`,
	} {
		if _, err := parseHealthSample(HostProbe, []byte(sampleAt(now, `{"name":"disk",`+fields+`}`))); err == nil {
			t.Errorf("accepted check fields %s", fields)
		}
	}
	for _, body := range [][]byte{
		healthBody(true, 2, samples[4], sampleAt(now+1)), healthBody(false, 2, samples[2], samples[1]),
		healthBody(false, 1, sampleAt(now-(24*time.Hour+10*time.Minute).Milliseconds()-1)),
		healthBody(true, 4, append(samples[:4:4], sampleAt(now+2*minuteMS+1))...),
	} {
		if _, err := parseHealthBatch(HostProbe, body, now); !errors.Is(err, ErrHealthTime) {
			t.Errorf("expected time error: %v", err)
		}
	}
}

func ingest(t *testing.T, r *Recorder, probe Probe, live bool, count int, samples ...string) int64 {
	t.Helper()
	accepted, err := r.IngestHealth(t.Context(), probe, healthBody(live, count, samples...))
	if err != nil {
		t.Fatal(err)
	}
	return accepted
}

func TestHealthDayOfflineAndRestart(t *testing.T) {
	first := time.Date(2026, 12, 11, 15, 56, 17, 0, time.UTC).UnixMilli()
	var now atomic.Int64
	now.Store(first)
	options := Options{DatabasePath: filepath.Join(t.TempDir(), "monitor.sqlite"), RetentionDays: 7, Now: now.Load, HostProbe: true}
	r := testRecorder(t, options)
	now.Add((24 * time.Hour).Milliseconds())
	// The first batch crosses UTC+8 midnight. Restart after one failure,
	// before the second failure can confirm its original collection time.
	for i := 0; i < 1440; i += 5 {
		var samples []string
		for j := i; j < i+5; j++ {
			status := "ok"
			if j == 4 || j == 5 {
				status = "fail"
			}
			samples = append(samples, sampleAt(first+int64(j)*minuteMS, result("server", status)))
		}
		want := minuteOf(first) + int64(i+4)*minuteMS
		if got := ingest(t, r, HostProbe, false, 5, samples...); got != want {
			t.Fatalf("batch at %d accepted through %d, want %d", i, got, want)
		}
		now.Add(10_000)
		if i == 0 {
			if err := r.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			r = testRecorder(t, options)
			if got := ingest(t, r, HostProbe, false, 5, samples...); got != want {
				t.Fatalf("lost acknowledgement advanced to %d", got)
			}
			now.Add(10_000)
		}
	}
	db := r.store.read
	if dbInt(t, db, "SELECT sum(ok+warn+fail) FROM monitor_health_hourly") != 1440 ||
		dbInt(t, db, "SELECT count(*) FROM monitor_health_hourly") != 25 ||
		dbInt(t, db, "SELECT ok FROM monitor_health_hourly WHERE hour_ts_ms=?", hourStart(time.UnixMilli(first))) != 4 ||
		dbInt(t, db, "SELECT fail FROM monitor_health_hourly WHERE hour_ts_ms=?", minuteOf(first)+4*minuteMS) != 2 ||
		dbInt(t, db, "SELECT count(*) FROM monitor_health_gaps") != 0 {
		t.Fatal("backfill was duplicated, skipped or assigned to the wrong hour")
	}
	if dbInt(t, db, `SELECT count(*) FROM monitor_health_incidents WHERE level='fail' AND start_ms=? AND end_ms=?`,
		first+4*minuteMS, first+6*minuteMS) != 1 ||
		dbInt(t, db, "SELECT live_received_ms FROM monitor_health_probes") != 0 {
		t.Fatal("history did not use the original collection times or changed the heartbeat")
	}
}

func TestHealthGapsAndIncidentBoundaries(t *testing.T) {
	first := time.Date(2026, 12, 11, 15, 0, 11, 0, time.UTC).UnixMilli()
	var now atomic.Int64
	now.Store(first)
	r := testRecorder(t, Options{DatabasePath: filepath.Join(t.TempDir(), "monitor.sqlite"), RetentionDays: 7, Now: now.Load, HostProbe: true})
	db := r.store.read
	send := func(i int64, status string) {
		t.Helper()
		now.Store(first + max(0, i)*minuteMS)
		var checks []string
		if status != "" {
			checks = append(checks, result("disk", status))
		}
		ingest(t, r, HostProbe, false, 1, sampleAt(first+i*minuteMS, checks...))
	}
	send(-1, "fail")
	send(2, "fail")
	send(4, "fail")
	send(5, "")
	send(6, "warn")
	if dbInt(t, db, "SELECT count(*) FROM monitor_health_incidents") != 0 ||
		dbInt(t, db, "SELECT count(*) FROM monitor_health_gaps WHERE start_ms=? AND end_ms=?", minuteOf(first), minuteOf(first)+2*minuteMS) != 1 ||
		dbInt(t, db, "SELECT sum(fail) FROM monitor_health_hourly") != 2 {
		t.Fatal("pre-enable minutes, gaps or omitted checks affected the streak")
	}
	send(7, "fail")
	if dbInt(t, db, "SELECT start_ms FROM monitor_health_incidents WHERE level='warn'") != first+6*minuteMS {
		t.Fatal("mixed non-ok streak did not open warning")
	}
	send(8, "fail")
	send(9, "ok")
	send(11, "ok")
	send(12, "")
	send(13, "ok")
	if dbInt(t, db, "SELECT start_ms FROM monitor_health_incidents WHERE level='fail' AND reason='test_fail' AND end_ms IS NULL") != first+6*minuteMS {
		t.Fatal("escalation lost its start or closed across a gap")
	}
	send(14, "ok")
	if dbInt(t, db, "SELECT count(*) FROM monitor_health_incidents") != 1 ||
		dbInt(t, db, "SELECT end_ms FROM monitor_health_incidents") != first+13*minuteMS {
		t.Fatal("escalation split the incident or recovery used confirmation time")
	}
	if err := r.store.prune(first+(30*24*time.Hour).Milliseconds(), 7); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"hourly", "incidents", "gaps"} {
		if dbInt(t, db, "SELECT count(*) FROM monitor_health_"+table) == 0 {
			t.Fatal("event retention removed health data")
		}
	}
	send(15, "fail")
	send(16, "fail")
	if err := r.store.prune(first+(367*24*time.Hour).Milliseconds(), 7); err != nil {
		t.Fatal(err)
	}
	if dbInt(t, db, "SELECT count(*) FROM monitor_health_hourly") != 0 || dbInt(t, db, "SELECT count(*) FROM monitor_health_gaps") != 0 ||
		dbInt(t, db, "SELECT count(*) FROM monitor_health_incidents") != 1 || dbInt(t, db, "SELECT count(*) FROM monitor_health_incidents WHERE end_ms IS NULL") != 1 {
		t.Fatal("366-day pruning must keep open incidents")
	}
}

func TestHealthOverviewOverlapAndDisabledHistory(t *testing.T) {
	base := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC).UnixMilli()
	var now atomic.Int64
	now.Store(base)
	options := Options{DatabasePath: filepath.Join(t.TempDir(), "monitor.sqlite"), RetentionDays: 7, Now: now.Load, HostProbe: true}
	r := testRecorder(t, options)
	now.Add(4 * minuteMS)
	ingest(t, r, HostProbe, true, 2, sampleAt(base+3*minuteMS, result("server", "fail")), sampleAt(base+4*minuteMS, result("server", "fail")))
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	options.HostProbe = false
	now.Add(10 * minuteMS)
	r = testRecorder(t, options)
	read := func(start, end int64) HealthOverview {
		t.Helper()
		view, err := r.HealthOverview(t.Context(), Window{StartMS: start, EndMS: end})
		if err != nil {
			t.Fatal(err)
		}
		return view
	}
	view := read(base+minuteMS, now.Load())
	if view.Probes[HostProbe].Enabled || len(view.Gaps) != 1 || view.Gaps[0].StartMS != base ||
		len(view.Incidents) != 1 || view.Incidents[0].EndMS == nil || *view.Incidents[0].EndMS != base+5*minuteMS {
		t.Fatal("disabled probe should retain history up to its last recorded minute")
	}
	view = read(base+4*minuteMS, now.Load())
	if len(view.Incidents) != 1 || len(view.Gaps) != 0 {
		t.Fatal("incorrect range overlap")
	}
	if view = read(base+5*minuteMS, now.Load()); len(view.Incidents) != 0 {
		t.Fatal("incident ending at the lower bound should be excluded")
	}
	dbExec(t, r.store.db, `WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<202)
INSERT INTO monitor_health_incidents(probe,check_name,level,reason,start_ms,end_ms)
SELECT 'host','server','warn','slow',?+n,?+n+1 FROM seq`, base, base)
	view = read(base, base+202)
	if len(view.Incidents) != 200 || view.Incidents[0].StartMS != base+201 || view.Incidents[199].StartMS != base+2 {
		t.Fatal("expected only the newest 200 incidents before the upper bound")
	}
}
