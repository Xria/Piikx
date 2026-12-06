package signal

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

func nextScreenshotEvent[T protocol.ServerMessage](client *testClient, kind string) T {
	client.t.Helper()
	message, err := protocol.DecodeServerMessage(client.next(kind).raw)
	if err != nil {
		client.t.Fatal(err)
	}
	return message.(T)
}

func subscribeScreenshot(client *testClient) {
	client.sendText(`{"type":"subscribe-debug-screenshot"}`)
	client.sendText(`{"type":"signaling-challenge","sequence":1}`)
	client.next("signaling-challenge-response")
}

func requestScreenshot(client *testClient, requestID string) {
	client.sendJSON(map[string]any{"type": "request-debug-screenshot", "requestId": requestID})
}

func TestDebugScreenshotAuthorityCooldownAndSubscription(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	h := startHarness(t, harnessOptions{now: now.Load})
	host, viewer, oldViewer := openClient(t, h), openClient(t, h), openClient(t, h)
	authenticate(t, host, h.room, protocol.RoleHost, "screenshot-host", -1, "", presenceOptions{roomSession: true, roomOnly: true})
	viewerAuth := authenticate(t, viewer, h.room, protocol.RoleViewer, "screenshot-viewer", -1, "", presenceOptions{})
	oldAuth := authenticate(t, oldViewer, h.room, protocol.RoleViewer, "screenshot-legacy", -1, "", presenceOptions{})
	subscribeScreenshot(viewer)

	requestScreenshot(viewer, "viewer-request")
	if message := nextScreenshotEvent[protocol.ErrorMessage](viewer, "error"); message.Code != "FORBIDDEN" {
		t.Fatalf("non-Host rejection = %+v", message)
	}
	requestScreenshot(host, "before-sharing")
	if message := nextScreenshotEvent[protocol.DebugScreenshotRejectedMessage](host, "debug-screenshot-rejected"); message.Reason != "no-active-share" {
		t.Fatalf("inactive share rejection = %+v", message)
	}
	host.sendJSON(map[string]any{
		"type": "start-sharing", "shareGeneration": "screenshot-share", "routePolicy": protocol.DefaultRoutePolicy,
	})
	host.next("sharing-started")
	requestScreenshot(host, "first-round")
	started := nextScreenshotEvent[protocol.DebugScreenshotStartedMessage](host, "debug-screenshot-started")
	supported := make(map[string]bool, len(started.Targets))
	for _, target := range started.Targets {
		supported[target.PeerID] = target.Supported
	}
	oldSupported, oldIncluded := supported[oldAuth.PeerID]
	if started.RequestID != "first-round" || len(started.Targets) != 2 || !supported[viewerAuth.PeerID] || !oldIncluded || oldSupported {
		t.Fatalf("targets = %+v", started)
	}
	request := nextScreenshotEvent[protocol.DebugScreenshotRequestMessage](viewer, "debug-screenshot-request")
	if request.RequestID != started.RequestID || !h.server.AuthorizeDebugScreenshotUpload(request.UploadToken) {
		t.Fatal("subscribed Viewer did not get a current upload credential")
	}
	// The challenge response comes after any request already queued for this Viewer.
	oldViewer.sendText(`{"type":"signaling-challenge","sequence":1}`)
	oldViewer.next("signaling-challenge-response")
	if _, ok := oldViewer.tryNext("debug-screenshot-request", 0); ok {
		t.Fatal("unsubscribed Viewer received a screenshot request")
	}

	now.Add(4_999)
	requestScreenshot(host, "cooldown-round")
	if message := nextScreenshotEvent[protocol.DebugScreenshotRejectedMessage](host, "debug-screenshot-rejected"); message.Reason != "cooldown" || message.RetryAfterMs == nil || *message.RetryAfterMs != 1 {
		t.Fatalf("cooldown rejection = %+v", message)
	}
	now.Add(1)
	requestScreenshot(host, "busy-round")
	if message := nextScreenshotEvent[protocol.DebugScreenshotRejectedMessage](host, "debug-screenshot-rejected"); message.Reason != "busy" {
		t.Fatalf("busy rejection = %+v", message)
	}
	viewer.sendText(`{"type":"debug-screenshot-failed","requestId":"first-round","reason":"no-frame"}`)
	if message := nextScreenshotEvent[protocol.DebugScreenshotFailedMessage](host, "debug-screenshot-failed"); message.PeerID != viewerAuth.PeerID || message.RequestID != started.RequestID || message.Reason != "no-frame" {
		t.Fatalf("Viewer failure = %+v", message)
	}
	if h.server.AuthorizeDebugScreenshotUpload(request.UploadToken) {
		t.Fatal("failure left an upload credential active")
	}
	requestScreenshot(host, "next-round")
	host.next("debug-screenshot-started")
	next := nextScreenshotEvent[protocol.DebugScreenshotRequestMessage](viewer, "debug-screenshot-request")
	now.Add(debugScreenshotBusyMs)
	requestScreenshot(host, "after-busy")
	host.next("debug-screenshot-started")
	viewer.next("debug-screenshot-request")
	if h.server.AuthorizeDebugScreenshotUpload(next.UploadToken) {
		t.Fatal("replacing an unanswered round left a stale upload credential")
	}
}

func TestDebugScreenshotPendingViewerDeparture(t *testing.T) {
	for _, action := range []string{"disconnect", "revoke", "replace"} {
		t.Run(action, func(t *testing.T) {
			h := startHarness(t, harnessOptions{})
			host, viewer := openClient(t, h), openClient(t, h)
			authenticate(t, host, h.room, protocol.RoleHost, "screenshot-host", -1, "", presenceOptions{})
			actor := authenticate(t, viewer, h.room, protocol.RoleViewer, "screenshot-viewer", -1, "", presenceOptions{})
			subscribeScreenshot(viewer)
			requestScreenshot(host, "pending-round")
			host.next("debug-screenshot-started")
			capture := nextScreenshotEvent[protocol.DebugScreenshotRequestMessage](viewer, "debug-screenshot-request")
			switch action {
			case "disconnect":
				h.closeClient(viewer)
			case "revoke":
				h.updateRoomAccess(protocol.RevokeViewerGrantRequest{Action: "revoke-viewer-grant"})
			case "replace":
				authenticate(t, openClient(t, h), h.room, protocol.RoleViewer, "screenshot-viewer", -1, "", presenceOptions{})
			}
			message := nextScreenshotEvent[protocol.DebugScreenshotFailedMessage](host, "debug-screenshot-failed")
			if message.RequestID != capture.RequestID || message.PeerID != actor.PeerID || message.Reason != "disconnected" {
				t.Fatalf("departure failure = %+v", message)
			}
			if h.server.AuthorizeDebugScreenshotUpload(capture.UploadToken) {
				t.Fatal("departure left an upload credential active")
			}
		})
	}
}

func TestDebugScreenshotReleasePaths(t *testing.T) {
	for _, action := range []string{"delete", "expiry-on-read", "expiry-on-heartbeat", "next-round", "host-disconnect", "host-replacement", "stop-sharing", "close-room", "server-close"} {
		t.Run(action, func(t *testing.T) {
			var now atomic.Int64
			now.Store(time.Now().UnixMilli())
			h := startHarness(t, harnessOptions{now: now.Load})
			host, viewer := openClient(t, h), openClient(t, h)
			authenticate(t, host, h.room, protocol.RoleHost, "screenshot-host", -1, "screenshot-share", presenceOptions{roomSession: true})
			authenticate(t, viewer, h.room, protocol.RoleViewer, "screenshot-viewer", -1, "", presenceOptions{})
			subscribeScreenshot(viewer)
			requestScreenshot(host, "release-round")
			host.next("debug-screenshot-started")
			capture := nextScreenshotEvent[protocol.DebugScreenshotRequestMessage](viewer, "debug-screenshot-request")
			data := []byte("opaque PNG bytes validated by the HTTP layer")
			if err := h.server.StoreDebugScreenshot(capture.UploadToken, DebugScreenshotUpload{PNG: data, Width: 1, Height: 1}); err != nil {
				t.Fatal(err)
			}
			ready := nextScreenshotEvent[protocol.DebugScreenshotReadyMessage](host, "debug-screenshot-ready")
			charged := func(want int64) {
				t.Helper()
				h.locked(func() {
					if h.server.debugScreenshotBytes != want {
						t.Fatalf("stored bytes = %d, want %d", h.server.debugScreenshotBytes, want)
					}
				})
			}
			charged(int64(len(data)))
			if got, ok := h.server.DebugScreenshot(ready.DownloadToken); !ok || string(got) != string(data) {
				t.Fatal("new download credential could not retrieve the image")
			}
			switch action {
			case "delete":
				if !h.server.ReleaseDebugScreenshot(ready.DownloadToken) {
					t.Fatal("could not release image")
				}
			case "expiry-on-read":
				now.Add(debugScreenshotTokenTTLMs)
				if _, ok := h.server.DebugScreenshot(ready.DownloadToken); ok {
					t.Fatal("expired image could still be read")
				}
			case "expiry-on-heartbeat":
				now.Add(debugScreenshotTokenTTLMs)
				h.locked(h.server.expireDebugScreenshots)
			case "next-round":
				now.Add(debugScreenshotCooldownMs)
				requestScreenshot(host, "round-replaces-old")
				host.next("debug-screenshot-started")
			case "host-disconnect":
				h.closeClient(host)
			case "host-replacement":
				authenticate(t, openClient(t, h), h.room, protocol.RoleHost, "screenshot-host", -1, "screenshot-share", presenceOptions{roomSession: true})
			case "stop-sharing":
				host.sendText(`{"type":"stop-sharing","shareGeneration":"screenshot-share"}`)
				viewer.next("sharing-stopped")
			case "close-room":
				host.sendText(`{"type":"abandon-room"}`)
				viewer.next("room-closed")
			case "server-close":
				h.close()
			}
			charged(0)
			if _, ok := h.server.DebugScreenshot(ready.DownloadToken); ok || h.server.ReleaseDebugScreenshot(ready.DownloadToken) {
				t.Fatal("retired download credential was still accepted")
			}
			charged(0)
		})
	}
}

func TestDebugClipRoundRelaysSignalsOnlyForCurrentTargets(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	h := startHarness(t, harnessOptions{now: now.Load})
	host, clipViewer, frameViewer := openClient(t, h), openClient(t, h), openClient(t, h)
	authenticate(t, host, h.room, protocol.RoleHost, "clip-host", -1, "clip-share", presenceOptions{roomSession: true})
	clipAuth := authenticate(t, clipViewer, h.room, protocol.RoleViewer, "clip-viewer", -1, "", presenceOptions{})
	frameAuth := authenticate(t, frameViewer, h.room, protocol.RoleViewer, "frame-viewer", -1, "", presenceOptions{})
	clipViewer.sendText(`{"type":"subscribe-debug-screenshot","clip":true}`)
	clipViewer.sendText(`{"type":"signaling-challenge","sequence":1}`)
	clipViewer.next("signaling-challenge-response")
	subscribeScreenshot(frameViewer)

	host.sendJSON(map[string]any{"type": "request-debug-screenshot", "requestId": "clip-round_0001", "clipSeconds": 5})
	started := nextScreenshotEvent[protocol.DebugScreenshotStartedMessage](host, "debug-screenshot-started")
	supported := map[string]bool{}
	for _, target := range started.Targets {
		supported[target.PeerID] = target.Supported
	}
	if len(started.Targets) != 2 || !supported[clipAuth.PeerID] || supported[frameAuth.PeerID] {
		t.Fatalf("clip targets = %+v", started)
	}
	request := nextScreenshotEvent[protocol.DebugClipRequestMessage](clipViewer, "debug-clip-request")
	if request.RequestID != "clip-round_0001" || request.Seconds != 5 {
		t.Fatalf("clip request = %+v", request)
	}
	// Challenges are rate limited, so the negative checks wait briefly instead.
	const quiet = 200 * time.Millisecond
	if _, ok := frameViewer.tryNext("debug-clip-request", quiet); ok {
		t.Fatal("a Viewer without clip support received a clip request")
	}

	offer := `{"type":"offer","sdp":"v=0 clip offer"}`
	clipViewer.sendText(`{"type":"debug-clip-signal","requestId":"clip-round_0001","description":` + offer + `}`)
	toHost := nextScreenshotEvent[protocol.DebugClipSignalMessage](host, "debug-clip-signal")
	if toHost.PeerID != clipAuth.PeerID || toHost.Description == nil || toHost.Description.SDP != "v=0 clip offer" {
		t.Fatalf("Viewer signal at Host = %+v", toHost)
	}
	host.sendJSON(map[string]any{"type": "debug-clip-signal", "requestId": "clip-round_0001", "peerId": frameAuth.PeerID,
		"candidate": map[string]any{"candidate": "candidate:to-non-target"}})
	host.sendJSON(map[string]any{"type": "debug-clip-signal", "requestId": "stale-round_0001", "peerId": clipAuth.PeerID,
		"candidate": map[string]any{"candidate": "candidate:stale"}})
	host.sendJSON(map[string]any{"type": "debug-clip-signal", "requestId": "clip-round_0001", "peerId": clipAuth.PeerID,
		"description": map[string]any{"type": "answer", "sdp": "v=0 clip answer"}})
	toViewer := nextScreenshotEvent[protocol.DebugClipSignalMessage](clipViewer, "debug-clip-signal")
	if toViewer.PeerID != "" || toViewer.Description == nil || toViewer.Description.SDP != "v=0 clip answer" {
		t.Fatalf("Host signal at Viewer = %+v", toViewer)
	}
	frameViewer.sendText(`{"type":"debug-clip-signal","requestId":"clip-round_0001","candidate":{"candidate":"candidate:outsider"}}`)
	if _, ok := host.tryNext("debug-clip-signal", quiet); ok {
		t.Fatal("a non-target Viewer signal reached the Host")
	}
	if _, ok := frameViewer.tryNext("debug-clip-signal", 0); ok {
		t.Fatal("a Host signal reached a non-target Viewer")
	}

	// The round holds the room for its recording plus the screenshot cooldown,
	// then a new round replaces it even though the Viewer never reported back.
	now.Add(9_999)
	requestScreenshot(host, "during-clip")
	if message := nextScreenshotEvent[protocol.DebugScreenshotRejectedMessage](host, "debug-screenshot-rejected"); message.Reason != "cooldown" || message.RetryAfterMs == nil || *message.RetryAfterMs != 1 {
		t.Fatalf("clip cooldown rejection = %+v", message)
	}
	now.Add(1)
	requestScreenshot(host, "after-clip")
	host.next("debug-screenshot-started")
	clipViewer.sendText(`{"type":"debug-clip-signal","requestId":"clip-round_0001","candidate":{"candidate":"candidate:late"}}`)
	clipViewer.next("debug-screenshot-request")
	if _, ok := host.tryNext("debug-clip-signal", quiet); ok {
		t.Fatal("a replaced clip round still relayed signals")
	}
}
