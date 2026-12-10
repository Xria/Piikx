package signal

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

func TestViewerReceiveFailurePresenceLifecycle(t *testing.T) {
	h := startHarness(t, harnessOptions{})
	const generation = "first_failure_share"
	host := openClient(t, h)
	authenticate(t, host, h.room, protocol.RoleHost, "failure_host", 1, generation,
		presenceOptions{viewerPresence: true, roomSession: true})
	viewer := openClient(t, h)
	viewerAuth := authenticate(t, viewer, h.room, protocol.RoleViewer, "rejecting_viewer", -1, "", presenceOptions{viewerPresence: true})
	other := openClient(t, h)
	otherAuth := authenticate(t, other, h.room, protocol.RoleViewer, "other_viewer", -1, "", presenceOptions{viewerPresence: true})
	report := func(client *testClient, share string, failure protocol.VideoReceiveFailure) {
		client.sendJSON(map[string]any{"type": "viewer-receive-failure", "shareGeneration": share, "failure": failure})
	}
	expectFailure := func(peerID string, failure protocol.VideoReceiveFailure) {
		nextViewerPresenceMatching(t, host, func(message presenceMessage) bool {
			return slices.ContainsFunc(message.Viewers, func(entry presenceEntry) bool {
				return entry.PeerID == peerID && entry.ReceiveFailure == failure && !isMediaReady(entry)
			})
		})
	}
	expectQuiet := func() {
		if message, ok := host.tryNext("viewer-presence", 30*time.Millisecond); ok {
			t.Fatalf("unexpected presence update: %s", message.raw)
		}
	}

	report(host, generation, protocol.AV1Rejected)
	host.sendJSON(map[string]any{"type": "set-display-name", "displayName": "Sharing Host"})
	nextViewerPresenceMatching(t, host, func(message presenceMessage) bool {
		return message.Viewers[0].DisplayName == "Sharing Host"
	})
	report(viewer, "previous_share_generation", protocol.AV1Rejected)
	viewer.sendJSON(map[string]any{"type": "set-display-name", "displayName": "Rejecting Viewer"})
	for _, client := range []*testClient{host, viewer, other} {
		nextViewerPresenceMatching(t, client, func(message presenceMessage) bool {
			return slices.ContainsFunc(message.Viewers, func(entry presenceEntry) bool {
				return entry.PeerID == viewerAuth.PeerID && entry.DisplayName == "Rejecting Viewer"
			})
		})
	}
	h.locked(func() {
		if len(h.server.shares[h.room.RoomID].receiveFailures) != 0 {
			t.Fatal("stored a failure from the Host or a stale generation")
		}
	})
	report(viewer, generation, protocol.AV1Rejected)
	expectFailure(viewerAuth.PeerID, protocol.AV1Rejected)
	for _, client := range []*testClient{viewer, other} {
		if raw := client.next("viewer-presence").raw; bytes.Contains(raw, []byte(`"receiveFailure"`)) {
			t.Fatalf("Viewer received private failure: %s", raw)
		}
	}
	report(viewer, generation, protocol.AV1Rejected)
	expectQuiet()
	report(viewer, generation, protocol.VideoRejected)
	expectFailure(viewerAuth.PeerID, protocol.VideoRejected)

	commitPreparedRoute(t, viewer)
	nextViewerPresenceMatching(t, host, func(message presenceMessage) bool {
		return slices.ContainsFunc(message.Viewers, func(entry presenceEntry) bool {
			return entry.PeerID == viewerAuth.PeerID && isMediaReady(entry) && entry.ReceiveFailure == ""
		})
	})
	h.locked(func() {
		if _, exists := h.server.shares[h.room.RoomID].receiveFailures[viewerAuth.PeerID]; exists {
			t.Fatal("media-ready Viewer still has a stored failure")
		}
	})

	report(other, generation, protocol.AV1Rejected)
	expectFailure(otherAuth.PeerID, protocol.AV1Rejected)
	host.sendJSON(map[string]any{"type": "stop-sharing", "shareGeneration": generation})
	other.next("sharing-stopped")
	const nextGeneration = "next_failure_share"
	host.sendJSON(map[string]any{"type": "start-sharing", "shareGeneration": nextGeneration, "routePolicy": protocol.DefaultRoutePolicy})
	host.next("sharing-started")
	h.locked(func() {
		share := h.server.shares[h.room.RoomID]
		if share.generation != nextGeneration || len(share.receiveFailures) != 0 {
			t.Fatalf("new share inherited receive failures: %+v", share)
		}
	})
	report(other, nextGeneration, protocol.AV1Rejected)
	expectFailure(otherAuth.PeerID, protocol.AV1Rejected)
	h.closeClient(other)
	if !waitFor(t, defaultWait, func() bool {
		cleared := false
		h.locked(func() {
			_, exists := h.server.shares[h.room.RoomID].receiveFailures[otherAuth.PeerID]
			cleared = !exists
		})
		return cleared
	}) {
		t.Fatal("departed Viewer still has a stored failure")
	}
}
