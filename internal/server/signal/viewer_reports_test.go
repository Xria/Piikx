package signal

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

func nextReportEvent[T protocol.ServerMessage](client *testClient, kind string) T {
	client.t.Helper()
	message, err := protocol.DecodeServerMessage(client.next(kind).raw)
	if err != nil {
		client.t.Fatal(err)
	}
	return message.(T)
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
		h := startHarness(t, harnessOptions{viewerReportUpload: true, now: func() int64 { return now }})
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
	h := startHarness(t, harnessOptions{viewerReportUpload: true, now: now.Load})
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
	if first.RequestID != started.RequestID || first.UploadToken == auto || !h.server.AuthorizeViewerReportUpload(first.UploadToken) {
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
	if second.RequestID != "second-round" || !h.server.AuthorizeViewerReportUpload(second.UploadToken) {
		t.Fatalf("second round Viewer request = %+v", second)
	}
	if h.server.AuthorizeViewerReportUpload(first.UploadToken) {
		t.Fatal("replaced round left an active token")
	}
	h.locked(func() {
		session := h.server.sessionsByID[sessionID]
		if session.nextViewerReportAtMs != wantNextAuto || session.viewerReportNonce != autoNonce {
			t.Fatalf("manual rounds changed the automatic upload state, next at %d", session.nextViewerReportAtMs)
		}
	})
	if !h.server.AuthorizeViewerReportUpload(auto) {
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
	if h.server.AuthorizeViewerReportUpload(request.UploadToken) {
		h.t.Fatal("failed report still has an active token")
	}
}

func TestViewerReportPendingViewerDeparture(t *testing.T) {
	for _, action := range []string{"disconnect", "revoke", "replace"} {
		t.Run(action, func(t *testing.T) {
			h := startHarness(t, harnessOptions{viewerReportUpload: true})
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
			h := startHarness(t, harnessOptions{viewerReportUpload: true, now: func() int64 { return now }})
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
	h := startHarness(t, harnessOptions{viewerReportUpload: true, now: now.Load, afterFunc: timers.afterFunc})
	host, _, peerID, request := startPendingViewerReport(h, false)
	now.Add(29_999)
	h.locked(h.server.expireViewerReportRounds)
	checkReportCooldown(host, "before-cooldown-ends", 1)
	if !h.server.AuthorizeViewerReportUpload(request.UploadToken) {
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
	h := startHarness(t, harnessOptions{viewerReportUpload: true, now: func() int64 { return now }})
	host, viewer, _, request := startPendingViewerReport(h, true)
	host.sendText(`{"type":"stop-sharing","shareGeneration":"report-share"}`)
	viewer.next("sharing-stopped")
	if !h.server.AuthorizeViewerReportUpload(request.UploadToken) {
		t.Fatal("stopping sharing invalidated a room report token")
	}
	checkReportCooldown(host, "after-stop-sharing", 30_000)
}

func TestViewerReportHostDepartureRetainsCooldown(t *testing.T) {
	for _, action := range []string{"disconnect", "replace"} {
		t.Run(action, func(t *testing.T) {
			var now atomic.Int64
			now.Store(time.Now().UnixMilli())
			h := startHarness(t, harnessOptions{viewerReportUpload: true, now: now.Load})
			host, _, _, request := startPendingViewerReport(h, false)
			if action == "disconnect" {
				h.closeClient(host)
			}
			nextHost := openClient(t, h)
			authenticate(t, nextHost, h.room, protocol.RoleHost, "report-host", -1, "", presenceOptions{roomSession: true, roomOnly: true})
			if h.server.AuthorizeViewerReportUpload(request.UploadToken) {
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
			h := startHarness(t, harnessOptions{viewerReportUpload: true})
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
			if h.server.AuthorizeViewerReportUpload(request.UploadToken) {
				t.Fatal("closing left an active report token")
			}
		})
	}
}
