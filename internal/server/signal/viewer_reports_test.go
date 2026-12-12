package signal

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/monitor"
	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
	"github.com/TNTcraftHIM/Piik/internal/server/sfu"
	"github.com/TNTcraftHIM/Piik/internal/server/sfu/sfutest"
)

func nextReportEvent[T protocol.ServerMessage](client *testClient, kind string) T {
	client.t.Helper()
	message, err := protocol.DecodeServerMessage(client.next(kind).raw)
	if err != nil {
		client.t.Fatal(err)
	}
	return message.(T)
}

func authorizeReportUpload(server *Server, token string) bool {
	_, ok := server.AuthorizeDebugReportUpload(token)
	return ok
}

func requestViewerReports(client *testClient, requestID string) {
	client.sendJSON(map[string]any{"type": "request-viewer-reports", "requestId": requestID})
}

func reportSignalBarrier(client *testClient) {
	client.sendText(`{"type":"signaling-challenge","sequence":1}`)
	client.next("signaling-challenge-response")
}

func subscribeViewerReport(client *testClient, status string) {
	client.sendJSON(map[string]any{"type": "subscribe-viewer-report", "status": status})
	reportSignalBarrier(client)
}

func exhaustViewerReportTestRoute(t *testing.T, viewer *testClient, prepared routeUpdate) {
	t.Helper()
	failMonitorRoute(viewer, "prepare", prepared.Revision, prepared.Candidate.ConnectionID)
	expectMatch(t, viewer.next("route-status").raw, `{"state":"failed","reason":"route-exhausted"}`)
}

func TestFirstWatchFailureRequestsViewerReport(t *testing.T) {
	h, clock, events := monitorHarness(t, harnessOptions{reportUpload: true})
	host := openClient(t, h)
	authenticate(t, host, h.room, protocol.RoleHost, "report-host", 1, testShareGeneration, presenceOptions{roomSession: true})
	viewer := openClient(t, h)
	authenticate(t, viewer, h.room, protocol.RoleViewer, "report-viewer", 0, "", presenceOptions{})
	subscribeViewerReport(viewer, "ready")

	issuedAt := clock.now()
	viewer.sendText(`{"type":"request-viewer-report-upload"}`)
	auto := nextReportEvent[protocol.ViewerReportUploadMessage](viewer, "viewer-report-upload").UploadToken
	viewer.sendText(`{"type":"request-debug-report-upload","manual":true}`)
	manual := nextReportEvent[protocol.DebugReportUploadMessage](viewer, "debug-report-upload").UploadToken
	exhaustViewerReportTestRoute(t, viewer, nextPreparedRoute(t, viewer))
	if last := events(); last[len(last)-1].Type != monitor.ViewerWatchFailed {
		t.Fatalf("route exhaustion did not record a first-watch failure: %+v", last)
	}
	first := nextReportEvent[protocol.ViewerReportRequestMessage](viewer, "viewer-report-request")
	if _, ok := viewer.tryNext("viewer-report-request", 0); ok {
		t.Fatal("one watch failure sent multiple report requests")
	}
	if role, ok := h.server.AuthorizeDebugReportUpload(first.UploadToken); !ok || role != "viewer" {
		t.Fatalf("failure token authorization = %q, %v", role, ok)
	}
	wantAuto := DebugReportGrant{RoomID: h.room.RoomID, Role: "viewer"}
	wantFailure := wantAuto
	wantFailure.ReportFor = monitor.FailureRef{TSMS: issuedAt, Type: monitor.ViewerWatchFailed, ShareSeq: 1, ViewerSeq: 1}
	if grant, ok := h.server.ConsumeDebugReportToken(first.UploadToken); !ok || grant != wantFailure {
		t.Fatalf("failure token grant = %+v, %v, want %+v", grant, ok, wantFailure)
	}
	if _, ok := h.server.ConsumeDebugReportToken(first.UploadToken); ok || authorizeReportUpload(h.server, first.UploadToken) {
		t.Fatal("failure token was reusable")
	}
	if grant, ok := h.server.ConsumeDebugReportToken(auto); !ok || grant != wantAuto {
		t.Fatalf("periodic token grant after watch failure = %+v, %v", grant, ok)
	}
	wantManual := DebugReportGrant{RoomID: h.room.RoomID, Role: "viewer", Manual: true, Receipt: true}
	if grant, ok := h.server.ConsumeDebugReportToken(manual); !ok || grant != wantManual {
		t.Fatalf("self-manual token grant after watch failure = %+v, %v", grant, ok)
	}
	sessionID, _, _ := protocol.SessionTokenParts(first.UploadToken)
	h.locked(func() {
		sess := h.server.sessionsByID[sessionID]
		if sess.nextReportAutoAtMs != issuedAt+reportAutoIntervalMs || sess.nextReportManualAtMs != issuedAt+reportManualCooldownMs {
			t.Fatalf("failure request changed upload schedules: auto at %d, self-manual at %d",
				sess.nextReportAutoAtMs, sess.nextReportManualAtMs)
		}
	})

	// New shares can fail again on the same Viewer connection.
	failNextShare := func(previous, next string) {
		host.sendJSON(map[string]any{"type": "stop-sharing", "shareGeneration": previous})
		viewer.next("sharing-stopped")
		host.sendJSON(map[string]any{"type": "start-sharing", "shareGeneration": next,
			"routePolicy": protocol.RoutePolicy{PeerOnly: true}})
		host.next("sharing-started")
		exhaustViewerReportTestRoute(t, viewer, nextPreparedRoute(t, viewer))
	}
	clock.advance(59_999)
	failNextShare(testShareGeneration, "report-cooldown-share")
	if _, ok := viewer.tryNext("viewer-report-request", 0); ok {
		t.Fatal("another watch failure requested a report within 60 seconds")
	}
	clock.advance(1)
	failNextShare("report-cooldown-share", "report-after-cooldown-share")
	later := nextReportEvent[protocol.ViewerReportRequestMessage](viewer, "viewer-report-request")
	if later.RequestID == first.RequestID || later.UploadToken == first.UploadToken {
		t.Fatal("later watch failure reused the request ID or token")
	}
	clock.advance(reportTokenTTLMs - 1)
	if !authorizeReportUpload(h.server, later.UploadToken) {
		t.Fatal("failure token expired before its TTL")
	}
	clock.advance(1)
	if _, ok := h.server.ConsumeDebugReportToken(later.UploadToken); ok || authorizeReportUpload(h.server, later.UploadToken) {
		t.Fatal("failure token was still valid at its expiry")
	}
}

func TestLostWatchRequestsViewerReport(t *testing.T) {
	fallback := &SfuFallback{Media: sfutest.New(),
		Admission: sfu.NewAdmission(sfu.AdmissionOptions{IngressCapacity: 1, EgressCapacity: 2})}
	h, _, events := monitorHarness(t, harnessOptions{reportUpload: true, sfu: fallback})
	host := openClient(t, h)
	authenticate(t, host, h.room, protocol.RoleHost, "report-host", 1, testShareGeneration, presenceOptions{})
	viewer := openClient(t, h)
	auth := authenticate(t, viewer, h.room, protocol.RoleViewer, "report-viewer", 0, "", presenceOptions{})
	subscribeViewerReport(viewer, "ready")
	readyMonitorRoute(t, viewer, nextPreparedRoute(t, viewer))
	var active activeViewerMediaEdge
	h.locked(func() { active, _ = h.server.router.resolveActiveViewerMediaEdge(h.room.RoomID, auth.PeerID) })
	failMonitorRoute(viewer, "active", active.revision, active.connectionID)
	recovery := nextPreparedRoute(t, viewer)
	if _, ok := viewer.tryNext("viewer-report-request", 0); ok {
		t.Fatal("interruption requested a report while recovery was still pending")
	}
	exhaustViewerReportTestRoute(t, viewer, recovery)
	recorded := events()
	if len(recorded) < 2 || recorded[len(recorded)-2].Type != monitor.ViewerWatchInterrupted ||
		recorded[len(recorded)-1].Type != monitor.ViewerWatchLost {
		t.Fatalf("route exhaustion did not record an interruption followed by a lost watch: %+v", recorded)
	}
	request := nextReportEvent[protocol.ViewerReportRequestMessage](viewer, "viewer-report-request")
	if !authorizeReportUpload(h.server, request.UploadToken) {
		t.Fatal("lost watch request carried an invalid report token")
	}
}

func TestWatchFailureSkipsIneligibleViewerReport(t *testing.T) {
	for _, test := range []struct {
		name, status          string
		reportUpload, monitor bool
	}{
		{"debug disabled", "debug-disabled", true, true},
		{"unsupported", "unsupported", true, true},
		{"upload unavailable", "ready", false, true},
		{"monitoring off", "ready", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := harnessOptions{reportUpload: test.reportUpload}
			var h *harness
			if test.monitor {
				h, _, _ = monitorHarness(t, options)
			} else {
				h = startHarness(t, options)
			}
			host := openClient(t, h)
			authenticate(t, host, h.room, protocol.RoleHost, "report-host", 1, testShareGeneration, presenceOptions{})
			viewer := openClient(t, h)
			authenticate(t, viewer, h.room, protocol.RoleViewer, "report-viewer", 0, "", presenceOptions{})
			subscribeViewerReport(viewer, test.status)
			exhaustViewerReportTestRoute(t, viewer, nextPreparedRoute(t, viewer))
			if _, ok := viewer.tryNext("viewer-report-request", 0); ok {
				t.Fatal("watch failure sent an ineligible Viewer a report request")
			}
		})
	}
}

func TestWatchFailurePreservesPendingHostReport(t *testing.T) {
	h, clock, _ := monitorHarness(t, harnessOptions{reportUpload: true})
	host, viewer, peerID, request := startPendingViewerReport(h, true)
	// A delayed failure notice for an unrelated request must leave this round pending.
	clock.advance(minSignalingChallengeIntervalMs)
	viewer.sendText(`{"type":"viewer-report-failed","requestId":"unknown-request","reason":"upload-failed"}`)
	reportSignalBarrier(viewer)
	exhaustViewerReportTestRoute(t, viewer, nextPreparedRoute(t, viewer))
	if _, ok := viewer.tryNext("viewer-report-request", 0); ok {
		t.Fatal("watch failure sent a report request while the Host's request was pending")
	}
	grant, ok := h.server.ConsumeDebugReportToken(request.UploadToken)
	if !ok || !grant.Manual || grant.RequestID != request.RequestID || grant.PeerID != peerID {
		t.Fatalf("Host round grant after watch failure = %+v, %v", grant, ok)
	}
	filename := fmt.Sprintf("viewer-manual-20261212T000000.000000000Z-r%s-1.json.gz", h.room.RoomID)
	h.server.CompleteManualDebugReport(grant, filename, "2026-12-12T00:00:00.000Z")
	saved := nextReportEvent[protocol.ViewerReportSavedMessage](host, "viewer-report-saved")
	if saved.RequestID != request.RequestID || saved.PeerID != peerID || saved.Filename != filename {
		t.Fatalf("Host round saved result = %+v", saved)
	}
}

func checkReportCooldown(host *testClient, requestID string, retryAfter protocol.Int) {
	host.t.Helper()
	requestViewerReports(host, requestID)
	rejected := nextReportEvent[protocol.ViewerReportRejectedMessage](host, "viewer-report-rejected")
	if rejected.RequestID != requestID || rejected.Reason != "cooldown" ||
		rejected.RetryAfterMs == nil || *rejected.RetryAfterMs != retryAfter {
		host.t.Fatalf("cooldown rejection = %+v, want %d ms", rejected, retryAfter)
	}
}

func TestViewerReportCollectionAuthority(t *testing.T) {
	t.Run("unavailable", func(t *testing.T) {
		h := startHarness(t, harnessOptions{})
		host := openClient(t, h)
		authenticate(t, host, h.room, protocol.RoleHost, "report-host", -1, "", presenceOptions{roomSession: true, roomOnly: true})
		requestViewerReports(host, "unavailable-round")
		rejected := nextReportEvent[protocol.ViewerReportRejectedMessage](host, "viewer-report-rejected")
		if rejected.RequestID != "unavailable-round" || rejected.Reason != "unavailable" || rejected.RetryAfterMs != nil {
			t.Fatalf("unavailable rejection = %+v", rejected)
		}
	})
	t.Run("empty room", func(t *testing.T) {
		now := time.Now().UnixMilli()
		h := startHarness(t, harnessOptions{reportUpload: true, now: func() int64 { return now }})
		host := openClient(t, h)
		authenticate(t, host, h.room, protocol.RoleHost, "report-host", -1, "", presenceOptions{roomSession: true, roomOnly: true})
		requestViewerReports(host, "empty-round")
		started := nextReportEvent[protocol.ViewerReportStartedMessage](host, "viewer-report-started")
		if started.RequestID != "empty-round" || started.Targets == nil || len(started.Targets) != 0 {
			t.Fatalf("empty room round = %+v", started)
		}
		checkReportCooldown(host, "after-empty-round", 30_000)
	})
}

func TestViewerReportCollectionTargetsCooldownAndAutomaticToken(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	h := startHarness(t, harnessOptions{reportUpload: true, now: now.Load})
	host := openClient(t, h)
	authenticate(t, host, h.room, protocol.RoleHost, "report-host", -1, "", presenceOptions{roomSession: true, roomOnly: true})

	viewers := make(map[string]*testClient)
	wantTargets := make(map[string]protocol.ViewerReportTarget)
	for i, status := range []string{"ready", "debug-disabled", "unsupported", ""} {
		name := fmt.Sprintf("Viewer %d", i+1)
		viewer := openClient(t, h)
		viewers[status] = viewer
		auth := authenticate(t, viewer, h.room, protocol.RoleViewer, fmt.Sprintf("report-viewer-%d", i), -1, "", presenceOptions{displayName: name})
		if status != "" {
			subscribeViewerReport(viewer, status)
		}
		targetStatus := []string{"waiting", "debug-disabled", "unsupported", "unsupported"}[i]
		wantTargets[auth.PeerID] = protocol.ViewerReportTarget{PeerID: auth.PeerID, DisplayName: protocol.DisplayName(name), Status: targetStatus}
	}
	ready := viewers["ready"]
	requestViewerReports(ready, "viewer-request")
	if message := nextReportEvent[protocol.ErrorMessage](ready, "error"); message.Code != "FORBIDDEN" {
		t.Fatalf("non-Host rejection = %+v", message)
	}
	now.Add(minSignalingChallengeIntervalMs)
	ready.sendText(`{"type":"request-viewer-report-upload"}`)
	auto := nextReportEvent[protocol.ViewerReportUploadMessage](ready, "viewer-report-upload").UploadToken
	sessionID, autoNonce, _ := protocol.SessionTokenParts(auto)
	wantNextAuto := now.Load() + (4 * time.Minute).Milliseconds()

	requestViewerReports(host, "first-round")
	started := nextReportEvent[protocol.ViewerReportStartedMessage](host, "viewer-report-started")
	if started.RequestID != "first-round" || len(started.Targets) != len(wantTargets) {
		t.Fatalf("first round = %+v", started)
	}
	for _, target := range started.Targets {
		if wantTargets[target.PeerID] != target {
			t.Fatalf("target = %+v, want %+v", target, wantTargets[target.PeerID])
		}
		delete(wantTargets, target.PeerID)
	}
	first := nextReportEvent[protocol.ViewerReportRequestMessage](ready, "viewer-report-request")
	if first.RequestID != started.RequestID || first.UploadToken == auto || !authorizeReportUpload(h.server, first.UploadToken) {
		t.Fatalf("first round Viewer request = %+v", first)
	}
	for _, status := range []string{"debug-disabled", "unsupported", ""} {
		viewer := viewers[status]
		reportSignalBarrier(viewer)
		if _, ok := viewer.tryNext("viewer-report-request", 0); ok {
			t.Fatalf("Viewer with subscription %q received an upload request", status)
		}
	}

	now.Add(29_999)
	checkReportCooldown(host, "cooldown-round", 1)
	now.Add(1)
	requestViewerReports(host, "second-round")
	if second := nextReportEvent[protocol.ViewerReportStartedMessage](host, "viewer-report-started"); second.RequestID != "second-round" {
		t.Fatalf("round at 30 seconds = %+v", second)
	}
	second := nextReportEvent[protocol.ViewerReportRequestMessage](ready, "viewer-report-request")
	if second.RequestID != "second-round" || !authorizeReportUpload(h.server, second.UploadToken) {
		t.Fatalf("second round Viewer request = %+v", second)
	}
	if authorizeReportUpload(h.server, first.UploadToken) {
		t.Fatal("replaced round left an active token")
	}
	h.locked(func() {
		session := h.server.sessionsByID[sessionID]
		if session.nextReportAutoAtMs != wantNextAuto || session.reportAutoNonce != autoNonce {
			t.Fatalf("manual rounds changed the automatic upload state, next at %d", session.nextReportAutoAtMs)
		}
	})
	if !authorizeReportUpload(h.server, auto) {
		t.Fatal("manual rounds invalidated the automatic token")
	}
}

func startPendingViewerReport(h *harness, sharing bool) (host, viewer *testClient, peerID string, request protocol.ViewerReportRequestMessage) {
	h.t.Helper()
	host, viewer = openClient(h.t, h), openClient(h.t, h)
	presence := presenceOptions{roomSession: true, roomOnly: !sharing}
	var shareGeneration string
	if sharing {
		shareGeneration = "report-share"
	}
	authenticate(h.t, host, h.room, protocol.RoleHost, "report-host", -1, shareGeneration, presence)
	auth := authenticate(h.t, viewer, h.room, protocol.RoleViewer, "report-viewer", -1, "", presenceOptions{displayName: "Report viewer"})
	subscribeViewerReport(viewer, "ready")
	requestViewerReports(host, "pending-round")
	host.next("viewer-report-started")
	return host, viewer, auth.PeerID, nextReportEvent[protocol.ViewerReportRequestMessage](viewer, "viewer-report-request")
}

func checkViewerReportFailure(h *harness, host *testClient, peerID string, request protocol.ViewerReportRequestMessage, reason string) {
	h.t.Helper()
	failure := nextReportEvent[protocol.ViewerReportFailedMessage](host, "viewer-report-failed")
	if failure.RequestID != request.RequestID || failure.PeerID != peerID ||
		failure.DisplayName != "Report viewer" || failure.Reason != reason {
		h.t.Fatalf("Viewer report failure = %+v, want reason %q", failure, reason)
	}
	if authorizeReportUpload(h.server, request.UploadToken) {
		h.t.Fatal("failed report still has an active token")
	}
}

func TestViewerReportPendingViewerDeparture(t *testing.T) {
	for _, action := range []string{"disconnect", "revoke", "replace"} {
		t.Run(action, func(t *testing.T) {
			h := startHarness(t, harnessOptions{reportUpload: true})
			host, viewer, peerID, request := startPendingViewerReport(h, false)
			switch action {
			case "disconnect":
				h.closeClient(viewer)
			case "revoke":
				h.updateRoomAccess(protocol.RevokeViewerGrantRequest{Action: "revoke-viewer-grant"})
			case "replace":
				authenticate(t, openClient(t, h), h.room, protocol.RoleViewer, "report-viewer", -1, "", presenceOptions{})
			}
			checkViewerReportFailure(h, host, peerID, request, "disconnected")
		})
	}
}

func TestViewerReportViewerFailure(t *testing.T) {
	for _, reason := range []string{"upload-failed", "timeout"} {
		t.Run(reason, func(t *testing.T) {
			now := time.Now().UnixMilli()
			h := startHarness(t, harnessOptions{reportUpload: true, now: func() int64 { return now }})
			host, viewer, peerID, request := startPendingViewerReport(h, false)
			viewer.sendJSON(map[string]any{"type": "viewer-report-failed", "requestId": request.RequestID, "reason": reason})
			checkViewerReportFailure(h, host, peerID, request, reason)
			h.locked(h.server.expireViewerReportRounds)
			checkReportCooldown(host, "after-viewer-failure", 30_000)
		})
	}
}

func TestViewerReportHeartbeatExpiry(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	timers := &timerQueue{}
	h := startHarness(t, harnessOptions{reportUpload: true, now: now.Load, afterFunc: timers.afterFunc})
	host, _, peerID, request := startPendingViewerReport(h, false)
	now.Add(29_999)
	h.locked(h.server.expireViewerReportRounds)
	checkReportCooldown(host, "before-cooldown-ends", 1)
	if !authorizeReportUpload(h.server, request.UploadToken) {
		t.Fatal("heartbeat cleanup expired the token during cooldown")
	}
	now.Add(30_001)
	timers.fire(time.Minute)
	checkViewerReportFailure(h, host, peerID, request, "timeout")
	requestViewerReports(host, "after-timeout")
	host.next("viewer-report-started")
}

func TestViewerReportSurvivesStopSharing(t *testing.T) {
	now := time.Now().UnixMilli()
	h := startHarness(t, harnessOptions{reportUpload: true, now: func() int64 { return now }})
	host, viewer, _, request := startPendingViewerReport(h, true)
	host.sendText(`{"type":"stop-sharing","shareGeneration":"report-share"}`)
	viewer.next("sharing-stopped")
	if !authorizeReportUpload(h.server, request.UploadToken) {
		t.Fatal("stopping sharing invalidated a room report token")
	}
	checkReportCooldown(host, "after-stop-sharing", 30_000)
}

func TestViewerReportHostDepartureRetainsCooldown(t *testing.T) {
	for _, action := range []string{"disconnect", "replace"} {
		t.Run(action, func(t *testing.T) {
			var now atomic.Int64
			now.Store(time.Now().UnixMilli())
			h := startHarness(t, harnessOptions{reportUpload: true, now: now.Load})
			host, _, _, request := startPendingViewerReport(h, false)
			if action == "disconnect" {
				h.closeClient(host)
			}
			nextHost := openClient(t, h)
			authenticate(t, nextHost, h.room, protocol.RoleHost, "report-host", -1, "", presenceOptions{roomSession: true, roomOnly: true})
			if authorizeReportUpload(h.server, request.UploadToken) {
				t.Fatal("Host departure left an active token")
			}
			h.locked(func() {
				round := h.server.viewerReportRounds[h.room.RoomID]
				if round == nil || len(round.pending) != 0 || round.hostSessionID != "" {
					t.Fatal("Host departure did not clear the pending round while retaining its cooldown")
				}
			})
			now.Add(29_999)
			checkReportCooldown(nextHost, "after-host-departure", 1)
			now.Add(1)
			requestViewerReports(nextHost, "after-cooldown")
			nextHost.next("viewer-report-started")
		})
	}
}

func TestViewerReportRoundClearedOnClose(t *testing.T) {
	for _, action := range []string{"room", "server"} {
		t.Run(action, func(t *testing.T) {
			h := startHarness(t, harnessOptions{reportUpload: true})
			host, viewer, _, request := startPendingViewerReport(h, false)
			if action == "room" {
				host.sendText(`{"type":"abandon-room"}`)
				viewer.next("room-closed")
			} else {
				h.close()
			}
			h.locked(func() {
				if len(h.server.viewerReportRounds) != 0 {
					t.Fatal("closing left a manual report round or cooldown behind")
				}
			})
			if authorizeReportUpload(h.server, request.UploadToken) {
				t.Fatal("closing left an active report token")
			}
		})
	}
}

// Both roles use the same classified token endpoint, but a token only grants
// the role and mode of the session that requested it. Automatic and manual
// issuance keep independent cooldowns.
func TestDebugReportUploadTokensAreRoleScopedAndClassified(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	h := startHarness(t, harnessOptions{reportUpload: true, now: now.Load})
	host := openClient(t, h)
	authenticate(t, host, h.room, protocol.RoleHost, "report-host", -1, "", presenceOptions{roomSession: true, roomOnly: true})
	viewer := openClient(t, h)
	authenticate(t, viewer, h.room, protocol.RoleViewer, "report-viewer", -1, "", presenceOptions{})

	now.Add(minSignalingChallengeIntervalMs)
	host.sendJSON(map[string]any{"type": "request-debug-report-upload"})
	auto := nextReportEvent[protocol.DebugReportUploadMessage](host, "debug-report-upload")
	if auto.Role != "host" || auto.Manual {
		t.Fatalf("host automatic token = %+v", auto)
	}
	if role, ok := h.server.AuthorizeDebugReportUpload(auto.UploadToken); !ok || role != "host" {
		t.Fatalf("automatic token role = %q, %v", role, ok)
	}
	grant, ok := h.server.ConsumeDebugReportToken(auto.UploadToken)
	if !ok || grant.Role != "host" || grant.Manual || grant.Receipt || grant.RoomID != h.room.RoomID {
		t.Fatalf("host automatic grant = %+v, %v", grant, ok)
	}
	if _, ok := h.server.ConsumeDebugReportToken(auto.UploadToken); ok {
		t.Fatal("automatic token was reusable")
	}

	// The automatic interval suppresses a second token without a response.
	host.sendJSON(map[string]any{"type": "request-debug-report-upload"})
	host.sendText(`{"type":"signaling-challenge","sequence":1}`)
	host.next("signaling-challenge-response")
	if _, ok := host.tryNext("debug-report-upload", 0); ok {
		t.Fatal("automatic token ignored its cooldown")
	}
	now.Add(4 * time.Minute.Milliseconds())
	host.sendJSON(map[string]any{"type": "request-debug-report-upload"})
	if next := nextReportEvent[protocol.DebugReportUploadMessage](host, "debug-report-upload"); next.Role != "host" || next.Manual {
		t.Fatalf("later automatic token = %+v", next)
	}

	host.sendJSON(map[string]any{"type": "request-debug-report-upload", "manual": true})
	manual := nextReportEvent[protocol.DebugReportUploadMessage](host, "debug-report-upload")
	if manual.Role != "host" || !manual.Manual {
		t.Fatalf("host manual token = %+v", manual)
	}
	manualGrant, ok := h.server.ConsumeDebugReportToken(manual.UploadToken)
	if !ok || manualGrant.Role != "host" || !manualGrant.Manual || !manualGrant.Receipt {
		t.Fatalf("host manual grant = %+v, %v", manualGrant, ok)
	}
	host.sendJSON(map[string]any{"type": "request-debug-report-upload", "manual": true})
	host.sendText(`{"type":"signaling-challenge","sequence":1}`)
	host.next("signaling-challenge-response")
	if _, ok := host.tryNext("debug-report-upload", 0); ok {
		t.Fatal("manual token ignored its cooldown")
	}
	now.Add((60 * time.Second).Milliseconds())
	host.sendJSON(map[string]any{"type": "request-debug-report-upload", "manual": true})
	if next := nextReportEvent[protocol.DebugReportUploadMessage](host, "debug-report-upload"); !next.Manual {
		t.Fatalf("manual token after cooldown = %+v", next)
	}

	// The legacy Viewer request keeps its old message but shares the automatic
	// state and grants only the Viewer role.
	viewer.sendText(`{"type":"request-viewer-report-upload"}`)
	legacy := nextReportEvent[protocol.ViewerReportUploadMessage](viewer, "viewer-report-upload").UploadToken
	legacyGrant, ok := h.server.ConsumeDebugReportToken(legacy)
	if !ok || legacyGrant.Role != "viewer" || legacyGrant.Manual || legacyGrant.Receipt {
		t.Fatalf("legacy viewer grant = %+v, %v", legacyGrant, ok)
	}

	viewer.sendJSON(map[string]any{"type": "request-debug-report-upload", "manual": true})
	viewerManual := nextReportEvent[protocol.DebugReportUploadMessage](viewer, "debug-report-upload")
	if viewerManual.Role != "viewer" || !viewerManual.Manual {
		t.Fatalf("viewer manual token = %+v", viewerManual)
	}
	viewerGrant, ok := h.server.ConsumeDebugReportToken(viewerManual.UploadToken)
	if !ok || viewerGrant.Role != "viewer" || !viewerGrant.Receipt {
		t.Fatalf("viewer manual grant = %+v, %v", viewerGrant, ok)
	}
}
