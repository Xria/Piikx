package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/config"
	"github.com/TNTcraftHIM/Piik/internal/server/monitor"
	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

func TestDisabledMonitorRoutesReturnPrivateNotFound(t *testing.T) {
	configuration := testConfig(t)
	configuration.PublicBaseURL.Path = "/piik/"
	h := start(t, Options{Config: configuration})
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, monitorAuthPath}, {http.MethodDelete, monitorAuthPath}, {http.MethodGet, monitorOverviewPath},
		{http.MethodGet, monitorSeriesPath}, {http.MethodGet, monitorFailuresPath}, {http.MethodPost, monitorTestAlertPath},
		{http.MethodPost, monitorHealthPath}, {http.MethodGet, monitorHealthOverviewPath}, {http.MethodPost, monitorAgoraQuotaPath},
	} {
		h.do(route.method, "/piik"+route.path).expectStatus(http.StatusNotFound).
			expectHeader("Cache-Control", "no-store").expectHeader("X-Content-Type-Options", "nosniff")
	}
}

func TestMonitorAuthUsesIndependentSecureCookieAndGlobalLimit(t *testing.T) {
	configuration := testConfig(t)
	configuration.Env = config.EnvironmentProduction
	configuration.PublicBaseURL.Path = "/piik/"
	configuration.Monitor = &config.MonitorConfig{
		DatabasePath: filepath.Join(t.TempDir(), "monitor.sqlite"), AccessPassword: testAccessPassword, RetentionDays: 90,
	}
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	h := start(t, Options{Config: configuration, Now: now.Load})
	h.baseURL += "/piik"
	password, err := json.Marshal(map[string]string{"password": testAccessPassword})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{monitorOverviewPath, monitorSeriesPath, monitorFailuresPath, monitorHealthOverviewPath} {
		h.do(http.MethodGet, path).expectStatus(http.StatusUnauthorized).
			expectHeader("Cache-Control", "no-store").expectHeader("X-Content-Type-Options", "nosniff")
	}
	h.do(http.MethodPost, monitorTestAlertPath, withOrigin(allowedOrigin)).expectStatus(http.StatusUnauthorized)
	site := h.cookie()
	h.do(http.MethodPost, monitorAgoraQuotaPath, withCookie(site), withOrigin(allowedOrigin)).expectStatus(http.StatusUnauthorized)
	h.do(http.MethodGet, monitorOverviewPath, withCookie(site)).expectStatus(http.StatusUnauthorized)
	h.do(http.MethodPost, monitorAuthPath, withOrigin("https://foreign.test"), withJSON(string(password))).expectStatus(http.StatusForbidden)
	h.do(http.MethodDelete, monitorAuthPath).expectStatus(http.StatusForbidden)
	h.do(http.MethodPost, monitorAuthPath, withOrigin(allowedOrigin), withJSON(`{"password":null}`)).expectStatus(http.StatusBadRequest)
	for range 5 {
		h.do(http.MethodPost, monitorAuthPath, withOrigin(allowedOrigin), withJSON(`{"password":"wrong"}`)).expectStatus(http.StatusUnauthorized)
	}
	login := func() reply {
		return h.do(http.MethodPost, monitorAuthPath, withOrigin(allowedOrigin), withJSON(string(password)))
	}
	login().expectStatus(http.StatusTooManyRequests).expectHeader("Retry-After", "900")
	now.Add((15*time.Minute - time.Millisecond).Milliseconds())
	login().expectStatus(http.StatusTooManyRequests).expectHeader("Retry-After", "1")
	now.Add(1)
	response := login().expect(http.StatusOK, `{"authenticated":true}`)
	cookie := response.header.Get("Set-Cookie")
	if !strings.HasPrefix(cookie, "__Host-piik-monitor-access=v1.") ||
		!strings.HasSuffix(cookie, "; Path=/; Max-Age=86400; HttpOnly; SameSite=Strict; Secure") {
		t.Fatalf("unexpected monitor cookie attributes: %q", cookie)
	}
	monitorCookie := cookiePair(t, cookie)
	h.do(http.MethodPost, monitorAgoraQuotaPath, withCookie(monitorCookie), withOrigin(allowedOrigin)).expectStatus(http.StatusServiceUnavailable)
	h.do(http.MethodGet, "/api/site-access", withCookie(monitorCookie)).expect(http.StatusOK, `{"required":true,"authenticated":false}`)
	// Replacing the cookie's name still cannot authenticate with the other gate's signature.
	renamed := strings.Replace(site, "piik-site-access", "piik-monitor-access", 1)
	h.do(http.MethodGet, monitorOverviewPath, withCookie(renamed)).expectStatus(http.StatusUnauthorized)
	h.do(http.MethodGet, monitorOverviewPath, withCookie(monitorCookie)).expectStatus(http.StatusOK)
	h.do(http.MethodPost, monitorTestAlertPath, withCookie(monitorCookie), withOrigin("https://foreign.test")).expectStatus(http.StatusForbidden)
	h.do(http.MethodPost, monitorTestAlertPath, withCookie(monitorCookie), withOrigin(allowedOrigin)).expect(http.StatusOK, `{"results":[]}`)
	h.do(http.MethodDelete, monitorAuthPath, withOrigin(allowedOrigin), withCookie(monitorCookie)).
		expect(http.StatusOK, `{"authenticated":false}`).
		expectHeader("Set-Cookie", "__Host-piik-monitor-access=; Path=/; Max-Age=0; HttpOnly; SameSite=Strict; Secure")
}

func TestMonitorAgoraQuotaCorrectionAndOverview(t *testing.T) {
	configuration := testConfig(t)
	configuration.SFU = &config.SFUConfig{ListenHost: "127.0.0.1"}
	configuration.Agora = &config.AgoraConfig{
		AppID: strings.Repeat("a", 32), Certificate: strings.Repeat("b", 32),
		MonthlyMinutes: 100, UsagePath: filepath.Join(t.TempDir(), "agora.json"),
	}
	configuration.Monitor = &config.MonitorConfig{
		DatabasePath: filepath.Join(t.TempDir(), "monitor.sqlite"), AccessPassword: "monitor-password", RetentionDays: 90,
	}
	h := start(t, Options{Config: configuration})
	login := h.do(http.MethodPost, monitorAuthPath, withOrigin(allowedOrigin), withJSON(`{"password":"monitor-password"}`)).expectStatus(http.StatusOK)
	cookie := withCookie(cookiePair(t, login.header.Get("Set-Cookie")))
	response := h.do(http.MethodGet, monitorOverviewPath, cookie).expectStatus(http.StatusOK)
	usage := h.agora.Usage("")
	var overview monitorOverviewBody
	if err := json.Unmarshal([]byte(response.body), &overview); err != nil || overview.Agora == nil ||
		overview.Agora.Month != usage.Month || overview.Agora.BudgetSeconds != 6000 || overview.Agora.UsedSeconds != 0 {
		t.Fatalf("Agora usage response = %s, %v", response.body, err)
	}
	h.do(http.MethodGet, monitorAgoraQuotaPath, cookie).expectStatus(http.StatusMethodNotAllowed)
	h.do(http.MethodPost, monitorAgoraQuotaPath, cookie, withOrigin("https://foreign.test")).expectStatus(http.StatusForbidden)
	h.do(http.MethodPost, monitorAgoraQuotaPath, cookie).expectStatus(http.StatusForbidden)
	correct := func(body string) reply {
		return h.do(http.MethodPost, monitorAgoraQuotaPath, cookie, withOrigin(allowedOrigin), withJSON(body))
	}
	for _, value := range []string{"null", "-1", "101", "1.5", `"23"`} {
		correct(fmt.Sprintf(`{"month":%q,"remainingMinutes":%s}`, usage.Month, value)).expectStatus(http.StatusBadRequest)
	}
	correct(fmt.Sprintf(`{"month":%q}`, usage.Month)).expectStatus(http.StatusBadRequest)
	correct(`{"month":"2000-01","remainingMinutes":0}`).expectStatus(http.StatusBadRequest)
	if got := h.agora.Usage(""); got != usage {
		t.Fatalf("invalid correction changed the meter: %+v", got)
	}
	saved := correct(fmt.Sprintf(`{"month":%q,"remainingMinutes":82}`, usage.Month)).expectStatus(http.StatusOK)
	var updated monitorAgoraUsage
	if err := json.Unmarshal([]byte(saved.body), &updated); err != nil || updated.UsedSeconds != 1080 || updated.BudgetSeconds != 6000 {
		t.Fatalf("corrected usage = %s, %v", saved.body, err)
	}
	response = h.do(http.MethodGet, monitorOverviewPath, cookie).expectStatus(http.StatusOK)
	if err := json.Unmarshal([]byte(response.body), &overview); err != nil || overview.Agora == nil || *overview.Agora != updated {
		t.Fatalf("overview after correction = %s, %v", response.body, err)
	}
}

func TestMonitorQueriesAndTestAlert(t *testing.T) {
	var tests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/notify/piik" || r.Header.Get("Authorization") != "Bearer relay-token" {
			t.Error("unexpected relay request")
		}
		if payload["type"] == "info" && payload["title"] == "监控测试" {
			tests.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(target.Close)
	configuration := testConfig(t)
	configuration.PublicBaseURL.Path = "/piik/"
	configuration.Monitor = &config.MonitorConfig{
		DatabasePath: filepath.Join(t.TempDir(), "monitor.sqlite"), AccessPassword: "monitor-password", RetentionDays: 90,
		AlertTargets:    []config.MonitorAlertTarget{{Format: "relay", URL: target.URL + "/notify/piik"}},
		AlertRelayToken: "relay-token", AlertCooldown: 5 * time.Minute,
	}
	now := time.Date(2026, 12, 12, 13, 30, 0, 0, time.UTC)
	h := start(t, Options{Config: configuration, Now: now.UnixMilli})
	h.baseURL += "/piik"
	login := h.do(http.MethodPost, monitorAuthPath, withOrigin(allowedOrigin), withJSON(`{"password":"monitor-password"}`)).expectStatus(http.StatusOK)
	cookie := withCookie(cookiePair(t, login.header.Get("Set-Cookie")))
	created, grant := createViewerReportRoom(t, h)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	openViewerReportSocket(t, ctx, h, protocol.AuthenticateHostMessage{
		Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleHost,
		RoomID: created.RoomID, ClientID: "monitor-host", Token: created.HostToken,
	})
	openViewerReportSocket(t, ctx, h, protocol.AuthenticateViewerMessage{
		Type: "authenticate", Protocol: protocol.SignalingProtocol, Role: protocol.RoleViewer,
		RoomID: created.RoomID, ClientID: "monitor-viewer", ViewerGrant: grant,
	})

	r := h.monitor.Load()
	ts := now.Add(-90 * time.Minute).UnixMilli()
	for i, route := range []string{"direct", "direct", "relay", "sfu", "agora"} {
		r.Record(monitor.Event{TSMS: ts, Type: monitor.ViewerWatchSucceeded, RoomID: "1234", ViewerSeq: int64(i + 1),
			RouteKind: route, DurationMS: []int64{200, 600, 1001, 2500, 65000}[i]})
	}
	for _, kind := range []monitor.EventType{monitor.ViewerWatchInterrupted, monitor.ViewerWatchRecovered, monitor.ViewerAbandoned} {
		r.Record(monitor.Event{TSMS: ts, Type: kind, RoomID: "1234"})
	}
	const filename = "viewer-manual-20261212T195500.123456789+0800-r1234-123456789.json.gz"
	r.Record(monitor.Event{TSMS: ts - (5 * time.Minute).Milliseconds(), Type: monitor.DebugReportSaved, RoomID: "1234", ReportFilename: filename})
	r.Record(monitor.Event{TSMS: ts + (10 * time.Minute).Milliseconds(), Type: monitor.DebugReportSaved, RoomID: "1234",
		ReportFilename: "viewer-manual-20261212T201000.123456789+0800-r1234-123456789.json.gz"})
	r.Record(monitor.Event{TSMS: ts, Type: monitor.ViewerWatchFailed, RoomID: "1234", ViewerSeq: 2, Reason: "first-frame-timeout",
		RoutePolicy: "p2p-sfu", AttemptedRoutes: "direct,sfu", DurationMS: 1234})
	r.Record(monitor.Event{TSMS: ts + 1, Type: monitor.ViewerWatchLost, RoomID: "4321", ViewerSeq: 3, Reason: "first-frame-timeout"})

	window, err := monitor.ParseRange("24h", now)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		overview, err := r.Overview(ctx, window)
		if err != nil {
			t.Fatal(err)
		}
		if overview.WatchFail == 1 && overview.Lost == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("did not commit monitor fixtures")
		}
		time.Sleep(20 * time.Millisecond)
	}

	alert := h.do(http.MethodPost, monitorTestAlertPath, cookie, withOrigin(allowedOrigin)).expectStatus(http.StatusOK)
	var delivery monitorTestAlertBody
	if err := json.Unmarshal([]byte(alert.body), &delivery); err != nil || len(delivery.Results) != 1 || tests.Load() != 1 {
		t.Fatalf("test alert = %s, %v", alert.body, err)
	}
	if result := delivery.Results[0]; result.Target != "relay#1" || result.Status != "ok" || result.Attempts != 1 ||
		result.LatencyMS < 0 || !strings.Contains(alert.body, `"latencyMs"`) {
		t.Fatalf("test delivery contract = %s", alert.body)
	}
	response := h.do(http.MethodGet, monitorOverviewPath+"?range=24h", cookie).expectStatus(http.StatusOK).
		expectHeader("Cache-Control", "no-store").expectHeader("X-Content-Type-Options", "nosniff")
	var overview monitorOverviewBody
	if err := json.Unmarshal([]byte(response.body), &overview); err != nil {
		t.Fatal(err)
	}
	if overview.Range != "24h" || overview.SuccessSamples != 6 || overview.WatchSuccess != 5 || overview.WatchFail != 1 ||
		overview.WatchAbandoned != 1 || overview.Interrupted != 1 || overview.Recovered != 1 || overview.Lost != 1 ||
		overview.SuccessRate == nil || *overview.SuccessRate != 5.0/6 || overview.DirectShare == nil || *overview.DirectShare != 0.4 ||
		overview.FirstFrame.P50MS == nil || *overview.FirstFrame.P50MS != 2000 || overview.Online.Shares != 1 || overview.Online.Viewers != 1 ||
		overview.SelfCheck.LastWriteMS == nil || *overview.SelfCheck.LastWriteMS != now.UnixMilli() ||
		len(overview.SelfCheck.Targets) != 1 || overview.SelfCheck.Targets[0].LastDelivery == nil || overview.Agora != nil ||
		strings.Contains(response.body, `"agora":{`) || strings.Contains(response.body, target.URL) || strings.Contains(response.body, "relay-token") {
		t.Fatalf("overview contract = %s", response.body)
	}
	for _, tc := range []struct {
		value          string
		hours, buckets int
	}{
		{"24h", 1, 24}, {"7d", 6, 28}, {"30d", 24, 30},
	} {
		response := h.do(http.MethodGet, monitorSeriesPath+"?range="+tc.value, cookie).expectStatus(http.StatusOK)
		var series monitor.Series
		if err := json.Unmarshal([]byte(response.body), &series); err != nil || series.BucketHours != tc.hours || len(series.Buckets) != tc.buckets {
			t.Fatalf("series %s contract = %s, %v", tc.value, response.body, err)
		}
		index := int((ts - series.StartMS) / (time.Duration(tc.hours) * time.Hour).Milliseconds())
		bucket := series.Buckets[index]
		if bucket.WatchSuccess != 5 || bucket.WatchFail != 1 || bucket.WatchAbandoned != 1 || bucket.Interrupted != 1 ||
			bucket.Recovered != 1 || bucket.Lost != 1 || bucket.Routes != (monitor.RouteCounts{Direct: 2, Relay: 1, SFU: 1, Agora: 1}) ||
			bucket.FirstFrame.P50MS == nil || *bucket.FirstFrame.P50MS != 2000 || bucket.FirstFrame.P90MS == nil ||
			*bucket.FirstFrame.P90MS != 60000 || !bucket.FirstFrame.P90AboveMax ||
			!strings.Contains(response.body, `"firstFrame":{"p50Ms":null,"p90Ms":null}`) {
			t.Fatalf("series bucket %s = %+v", tc.value, bucket)
		}
	}
	response = h.do(http.MethodGet, monitorFailuresPath+"?range=24h&limit=2", cookie).expectStatus(http.StatusOK)
	var failures monitor.Failures
	if err := json.Unmarshal([]byte(response.body), &failures); err != nil || len(failures.Recent) != 2 || len(failures.Reasons) != 1 ||
		failures.Reasons[0] != (monitor.FailureReason{Reason: "first-frame-timeout", Count: 2}) ||
		failures.Recent[0].EventType != monitor.ViewerWatchLost || failures.Recent[0].ReportFilename != "" {
		t.Fatalf("failure contract = %s, %v", response.body, err)
	}
	if detail := failures.Recent[1]; detail.Room != "1234" || detail.TimestampMS != ts || detail.ViewerSeq != 2 ||
		detail.DurationMS != 1234 || detail.NearbyReportFilename != filename || detail.ReportFilename != "" || strings.Join(detail.AttemptedRoutes, ",") != "direct,sfu" ||
		strings.Count(response.body, `"nearbyReportFilename"`) != 1 {
		t.Fatalf("failure detail = %s", response.body)
	}
	h.do(http.MethodGet, monitorSeriesPath+"?range=1d", cookie).expectStatus(http.StatusBadRequest)
	h.do(http.MethodGet, monitorFailuresPath+"?limit=51", cookie).expectStatus(http.StatusBadRequest)
}

func TestMonitorHealthProbeAuthenticationAndLimits(t *testing.T) {
	var now atomic.Int64
	started := time.Date(2026, 12, 12, 9, 5, 17, 0, time.UTC)
	now.Store(started.UnixMilli())
	configuration := testConfig(t)
	configuration.PublicBaseURL.Path = "/piik/"
	configuration.Monitor = &config.MonitorConfig{
		DatabasePath: filepath.Join(t.TempDir(), "monitor.sqlite"), AccessPassword: "monitor-password", RetentionDays: 90,
		ProbeTokenHost: strings.Repeat("fake-host", 4), ProbeTokenExternal: strings.Repeat("fake-external", 3),
	}
	h := start(t, Options{Config: configuration, Now: now.Load})
	host := withBearer(configuration.Monitor.ProbeTokenHost)
	external := withBearer(configuration.Monitor.ProbeTokenExternal)
	h.do(http.MethodPost, monitorHealthPath, host).expectStatus(http.StatusNotFound)
	h.baseURL += "/piik"
	post := func(auth requestOption, body string) reply {
		t.Helper()
		return h.do(http.MethodPost, monitorHealthPath, auth, withJSON(body))
	}
	h.do(http.MethodGet, monitorHealthPath, host).expectStatus(http.StatusMethodNotAllowed).expectHeader("Allow", "POST")
	h.do(http.MethodGet, monitorHealthOverviewPath, host).expectStatus(http.StatusUnauthorized)
	h.do(http.MethodPost, monitorHealthPath, withCookie(h.cookie())).expectStatus(http.StatusUnauthorized)
	login := h.do(http.MethodPost, monitorAuthPath, withOrigin(allowedOrigin), withJSON(`{"password":"monitor-password"}`)).expectStatus(http.StatusOK)
	cookie := withCookie(cookiePair(t, login.header.Get("Set-Cookie")))
	post(cookie, "{}").expectStatus(http.StatusUnauthorized)
	post(withBearer("fake-wrong"), "{}").expectStatus(http.StatusUnauthorized)
	post(host, `{"probe":"external"}`).expectStatus(http.StatusBadRequest)
	post(host, "{}").expectStatus(http.StatusTooManyRequests).expectHeader("Retry-After", "10")
	at := started.UnixMilli()
	ack := fmt.Sprintf(`{"acceptedThrough":%d}`, started.Truncate(time.Minute).UnixMilli())
	sample := fmt.Sprintf(`{"collectedAt":%d,"checks":[{"name":"https","status":"warn","reason":"slow"}]}`, at)
	body := `{"live":true,"commitCount":1,"samples":[` + sample + `]}`
	post(external, body).expect(http.StatusOK, ack).expectHeader("Cache-Control", "no-store").expectHeader("X-Content-Type-Options", "nosniff")
	now.Add(9_999)
	post(host, body).expectStatus(http.StatusTooManyRequests).expectHeader("Retry-After", "1")
	now.Add(1)
	post(host, body).expectStatus(http.StatusBadRequest) // host cannot report HTTPS
	post(external, strings.Replace(body, `"checks"`, `"image":"test","checks"`, 1)).expectStatus(http.StatusBadRequest)
	now.Add(10_000)
	post(host, strings.Repeat(" ", 16*1024+1)).expectStatus(http.StatusRequestEntityTooLarge)
	post(external, fmt.Sprintf(`{"live":true,"commitCount":2,"samples":[%s,%s]}`, sample, sample)).expectStatus(http.StatusUnprocessableEntity)
	now.Add(10_000)
	// Preserve the raw numeric representation when measuring compact bytes.
	large := fmt.Sprintf(`{"collectedAt":%d,"checks":[{"name":"disk","status":"ok","value":0.0}]}`, at)
	large = strings.Replace(large, "0.0", "0.0"+strings.Repeat("0", 3072-len(large)), 1)
	post(host, strings.Replace(body, sample, strings.Replace(large, "0.0", "0.00", 1), 1)).expectStatus(http.StatusBadRequest)
	now.Add(10_000)
	padded := strings.Replace(body, sample, strings.Replace(large, "[", "["+strings.Repeat(" ", 5000), 1), 1)
	padded += strings.Repeat(" ", 16*1024-len(padded))
	h.do(http.MethodPost, monitorHealthPath, host, withOrigin("https://unrelated.test"), withJSON(padded)).expect(http.StatusOK, ack)
	now.Add(10_000)
	post(host, padded).expect(http.StatusOK, ack)
	post(external, strings.Replace(body, `"live":true`, `"probe":"host","live":true`, 1)).expectStatus(http.StatusBadRequest)
	res := h.do(http.MethodGet, monitorHealthOverviewPath+"?range=7d", cookie).expectStatus(http.StatusOK)
	var view monitor.HealthOverview
	if err := json.Unmarshal([]byte(res.body), &view); err != nil || view.Range != "7d" || len(view.Hourly) != 2 ||
		view.Probes[monitor.ExternalProbe].Availability == nil || *view.Probes[monitor.ExternalProbe].Availability != 1 ||
		view.Probes[monitor.HostProbe].Availability != nil {
		t.Fatalf("invalid independent probe totals: %v", err)
	}
	for _, hour := range view.Hourly {
		if hour.OK+hour.Warn+hour.Fail != 1 {
			t.Fatal("duplicate or invalid batch counted")
		}
	}
}

func TestMonitorHealthOverviewAndRestart(t *testing.T) {
	var now atomic.Int64
	started := time.Date(2026, 12, 12, 8, 1, 0, 0, time.UTC).UnixMilli()
	now.Store(started)
	configuration := testConfig(t)
	configuration.Monitor = &config.MonitorConfig{
		DatabasePath: filepath.Join(t.TempDir(), "monitor.sqlite"), AccessPassword: "monitor-password", RetentionDays: 90,
		ProbeTokenHost: strings.Repeat("fake-host", 4),
	}
	options := Options{Config: configuration, Now: now.Load}
	h := start(t, options)
	login := func() requestOption {
		res := h.do(http.MethodPost, monitorAuthPath, withOrigin(allowedOrigin), withJSON(`{"password":"monitor-password"}`)).expectStatus(http.StatusOK)
		return withCookie(cookiePair(t, res.header.Get("Set-Cookie")))
	}
	cookie := login()
	h.do(http.MethodGet, monitorHealthOverviewPath+"?range=1d", cookie).expectStatus(http.StatusBadRequest)
	h.do(http.MethodPost, monitorHealthPath, withBearer(strings.Repeat("fake-external", 3))).expectStatus(http.StatusUnauthorized)
	overview := func() monitor.HealthOverview {
		t.Helper()
		res := h.do(http.MethodGet, monitorHealthOverviewPath, cookie).expectStatus(http.StatusOK)
		var view monitor.HealthOverview
		if err := json.Unmarshal([]byte(res.body), &view); err != nil || view.Range != "24h" || len(view.Probes) != 2 {
			t.Fatalf("invalid health overview: %v", err)
		}
		external := view.Probes[monitor.ExternalProbe]
		if external.Enabled || external.Stale || external.EnabledAt != nil || external.Availability != nil {
			t.Fatal("disabled probe published active state")
		}
		return view
	}
	host := overview().Probes[monitor.HostProbe]
	if !host.Enabled || *host.EnabledAt != started || host.LastLiveAt != nil || host.Stale ||
		*host.AcceptedThrough != started-60_000 || host.Availability != nil || len(host.Checks) != 9 {
		t.Fatal("unexpected newly enabled probe status")
	}
	checkWaiting := func(host *monitor.ProbeOverview) {
		t.Helper()
		for _, check := range host.Checks {
			if !check.Waiting || check.Status != "" || check.CollectedAt != nil || check.Value != nil {
				t.Fatalf("check %s retained an old result", check.Name)
			}
		}
	}
	checkWaiting(host)
	at := now.Add(6*60_000 + 1500)
	body := fmt.Sprintf(`{"live":true,"commitCount":4,"samples":[
{"collectedAt":%d,"checks":[{"name":"server","status":"fail","reason":"down","value":-1.5,"durationMs":0}]},
{"collectedAt":%d,"checks":[{"name":"server","status":"fail","reason":"down"}]},
{"collectedAt":%d,"checks":[{"name":"server","status":"warn","reason":"slow","value":3,"durationMs":5}]},
{"collectedAt":%d,"image":"test/image:v1.2+3","checks":[{"name":"server","status":"ok","value":0,"durationMs":2}]}
]}`, at-180_000, at-120_000, at-60_000, at)
	h.do(http.MethodPost, monitorHealthPath, withBearer(configuration.Monitor.ProbeTokenHost), withJSON(body)).expectStatus(http.StatusOK)
	view := overview()
	host = view.Probes[monitor.HostProbe]
	if host.Stale || *host.LastLiveAt != at || *host.AcceptedThrough != at-1500 || host.Image != "test/image:v1.2+3" ||
		*host.Availability != 0.5 || len(view.Gaps) != 1 || view.Gaps[0].StartMS != started || view.Gaps[0].EndMS != started+180_000 ||
		len(view.Incidents) != 1 || view.Incidents[0].StartMS != at-180_000 || view.Incidents[0].EndMS != nil || len(view.Hourly) != 1 {
		t.Fatal("wrong live state, availability, gap or open incident")
	}
	hour := view.Hourly[0]
	if hour.OK != 1 || hour.Warn != 1 || hour.Fail != 2 || *hour.AvgDurationMS != 7.0/3 || *hour.ValueMin != -1.5 || *hour.ValueMax != 3 {
		t.Fatal("missing or zero values contributed incorrectly to the hourly statistics")
	}
	for _, check := range host.Checks {
		if check.Name == "server" {
			if check.Waiting || check.Status != "ok" || *check.StatusSince != at || *check.CollectedAt != at || *check.DurationMS != 2 || *check.Value != 0 {
				t.Fatal("wrong latest server result")
			}
		} else if !check.Waiting {
			t.Fatal("missing check should wait for data")
		}
	}
	now.Add(5*60_000 + 1)
	host = overview().Probes[monitor.HostProbe]
	if !host.Stale {
		t.Fatal("stale probe still looks current")
	}
	checkWaiting(host)
	if err := h.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	h = start(t, options)
	cookie = login()
	host = overview().Probes[monitor.HostProbe]
	if !host.Stale || *host.LastLiveAt != at || host.Image != "" || *host.Availability != 0.5 {
		t.Fatal("restart lost progress or retained volatile results")
	}
	checkWaiting(host)
}

func TestMonitorHealthDatabaseUnavailable(t *testing.T) {
	configuration := testConfig(t)
	configuration.Monitor = &config.MonitorConfig{DatabasePath: t.TempDir(), AccessPassword: "test-only", ProbeTokenHost: strings.Repeat("fake-host", 4)}
	h := start(t, Options{Config: configuration})
	h.do(http.MethodPost, monitorHealthPath).expectStatus(http.StatusUnauthorized)
	h.do(http.MethodPost, monitorHealthPath, withBearer(configuration.Monitor.ProbeTokenHost), withJSON("{}")).expectStatus(http.StatusServiceUnavailable)
}
