package signal

import (
	"encoding/json"
	"testing"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
	"github.com/TNTcraftHIM/Piik/internal/server/sfu"
	"github.com/TNTcraftHIM/Piik/internal/server/sfu/sfutest"
)

func TestHostLiveRoutePolicySwitchesOneToOnePeerToRelayAndBack(t *testing.T) {
	media := agoraTestMedia{FakeMedia: &sfutest.FakeMedia{}}
	h := startHarness(t, harnessOptions{sfu: &SfuFallback{
		Media:     media,
		Admission: sfu.NewAdmission(sfu.AdmissionOptions{IngressCapacity: 2, EgressCapacity: 8}),
	}})
	host, viewer := openClient(t, h), openClient(t, h)
	initial := protocol.RoutePolicy{TopologyOptimization: true}
	authenticate(t, host, h.room, protocol.RoleHost, "live_policy_host", 2, testShareGeneration,
		presenceOptions{routePolicy: &initial})
	authenticate(t, viewer, h.room, protocol.RoleViewer, "live_policy_viewer", 0, "", presenceOptions{})

	// Establish the initial 1-on-1 direct P2P edge.
	direct := nextPreparedRoute(t, viewer)
	if direct.Candidate.Transport != "direct" {
		t.Fatalf("initial transport = %q; want direct", direct.Candidate.Transport)
	}
	viewer.sendJSON(map[string]any{"type": "route-ready", "revision": direct.Revision, "phase": "prepare"})
	_ = nextActiveRouteRevision(t, viewer, direct.Revision)

	// Viewer cannot mutate the room's route policy.
	viewer.sendJSON(map[string]any{
		"type":            "set-route-policy",
		"shareGeneration": testShareGeneration,
		"routePolicy":     protocol.RoutePolicy{SfuOnly: true},
	})
	expectMatch(t, viewer.next("error").raw, `{"code":"FORBIDDEN"}`)

	// Stale shareGeneration from the host is ignored.
	host.sendJSON(map[string]any{
		"type":            "set-route-policy",
		"shareGeneration": "stale_share_generation_1234",
		"routePolicy":     protocol.RoutePolicy{SfuOnly: true},
	})

	// Host switches the live share to forced relay without stopping capture.
	host.sendJSON(map[string]any{
		"type":            "set-route-policy",
		"shareGeneration": testShareGeneration,
		"routePolicy":     protocol.RoutePolicy{SfuOnly: true, TopologyOptimization: true},
	})
	for _, client := range []*testClient{host, viewer} {
		message, err := protocol.DecodeServerMessage(client.next("route-policy").raw)
		updated, ok := message.(protocol.RoutePolicyMessage)
		if err != nil || !ok || !updated.RoutePolicy.SfuOnly || updated.RoutePolicy.PeerOnly || updated.RoutePolicy.TopologyOptimization {
			t.Fatalf("switched route-policy = %+v, %v", updated, err)
		}
	}
	relayPrepare := nextPreparedRoute(t, viewer)
	if relayPrepare.Candidate.Transport != "sfu" {
		t.Fatalf("switched transport = %q; want sfu", relayPrepare.Candidate.Transport)
	}
	viewer.sendJSON(map[string]any{"type": "route-ready", "revision": relayPrepare.Revision, "phase": "prepare"})
	_ = nextActiveRouteRevision(t, viewer, relayPrepare.Revision)

	// Host turns forced relay back off mid-share; direct convergence returns the viewer to P2P.
	host.sendJSON(map[string]any{
		"type":            "set-route-policy",
		"shareGeneration": testShareGeneration,
		"routePolicy":     protocol.RoutePolicy{TopologyOptimization: true},
	})
	for _, client := range []*testClient{host, viewer} {
		message, err := protocol.DecodeServerMessage(client.next("route-policy").raw)
		updated, ok := message.(protocol.RoutePolicyMessage)
		if err != nil || !ok || updated.RoutePolicy.SfuOnly || updated.RoutePolicy.PeerOnly || !updated.RoutePolicy.TopologyOptimization {
			t.Fatalf("restored route-policy = %+v, %v", updated, err)
		}
	}
	directBack := nextPreparedRoute(t, viewer)
	if directBack.Candidate.Transport != "direct" {
		t.Fatalf("restored transport = %q; want direct", directBack.Candidate.Transport)
	}
	viewer.sendJSON(map[string]any{"type": "route-ready", "revision": directBack.Revision, "phase": "prepare"})
	_ = nextActiveRouteRevision(t, viewer, directBack.Revision)
}

func TestHostLiveRoutePolicyPreservesAgoraCarrierAndEnforcesQuota(t *testing.T) {
	media := &sfutest.FakeMedia{}
	relay, _ := signalTestAgora(t, media, 10, false, nil)
	h := startHarness(t, harnessOptions{sfu: &SfuFallback{
		Media:     relay,
		Agora:     relay,
		Admission: sfu.NewAdmission(sfu.AdmissionOptions{IngressCapacity: 2, EgressCapacity: 8}),
	}})
	host, viewer := openClient(t, h), openClient(t, h)
	initial := protocol.RoutePolicy{TopologyOptimization: true, Relay: protocol.RelayAgoraEconomy}
	authenticate(t, host, h.room, protocol.RoleHost, "live_agora_host", 2, testShareGeneration,
		presenceOptions{routePolicy: &initial})
	authenticate(t, viewer, h.room, protocol.RoleViewer, "live_agora_viewer", 0, "", presenceOptions{})

	direct := nextPreparedRoute(t, viewer)
	viewer.sendJSON(map[string]any{"type": "route-ready", "revision": direct.Revision, "phase": "prepare"})
	_ = nextActiveRouteRevision(t, viewer, direct.Revision)

	// Even if the payload omits relay, the active share's Agora carrier is preserved.
	host.sendJSON(map[string]any{
		"type":            "set-route-policy",
		"shareGeneration": testShareGeneration,
		"routePolicy":     protocol.RoutePolicy{SfuOnly: true},
	})
	for _, client := range []*testClient{host, viewer} {
		message, err := protocol.DecodeServerMessage(client.next("route-policy").raw)
		updated, ok := message.(protocol.RoutePolicyMessage)
		if err != nil || !ok || !updated.RoutePolicy.SfuOnly || updated.RoutePolicy.Relay != protocol.RelayAgoraEconomy {
			t.Fatalf("agora route-policy = %+v, %v", updated, err)
		}
	}
	relayPrepare := nextPreparedRoute(t, viewer)
	if relayPrepare.Candidate.Transport != "sfu" {
		t.Fatalf("agora switched transport = %q; want sfu", relayPrepare.Candidate.Transport)
	}
	publisher := nextAgoraConfig(t, host)
	_ = nextAgoraConfig(t, viewer)
	wire, _ := json.Marshal(agoraMediaMessage(publisher))
	host.sendText(string(wire))
	viewer.sendJSON(map[string]any{"type": "route-ready", "revision": relayPrepare.Revision, "phase": "prepare"})
	_ = nextActiveRouteRevision(t, viewer, relayPrepare.Revision)
}
