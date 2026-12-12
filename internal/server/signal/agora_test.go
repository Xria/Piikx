package signal

import (
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/agora"
	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
	"github.com/TNTcraftHIM/Piik/internal/server/route"
	"github.com/TNTcraftHIM/Piik/internal/server/sfu"
	"github.com/TNTcraftHIM/Piik/internal/server/sfu/sfutest"
)

type agoraTestMedia struct {
	*sfutest.FakeMedia
	sfu.VoiceRuntime
}

func (agoraTestMedia) RetirePublication(sfu.ResourceFence, string) func() error { return nil }

func signalTestAgora(t *testing.T, media *sfutest.FakeMedia, minutes int, badCertificate bool, exhausted func()) (*agora.Relay, func(time.Duration)) {
	t.Helper()
	var clock atomic.Int64
	clock.Store(time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC).UnixNano())
	certificate := strings.Repeat("b", 32)
	if badCertificate {
		certificate = "invalid"
	}
	relay := agora.New(agoraTestMedia{FakeMedia: media}, agora.Options{
		AppID: strings.Repeat("a", 32), Certificate: certificate, MonthlyMinutes: minutes,
		UsagePath: filepath.Join(t.TempDir(), "usage.json"), Exhausted: exhausted,
		Now: func() time.Time { return time.Unix(0, clock.Load()) },
	})
	t.Cleanup(func() {
		if err := relay.Close(); err != nil {
			t.Error(err)
		}
	})
	return relay, func(elapsed time.Duration) { clock.Add(int64(elapsed)) }
}

func lastAgoraTestConfig(t *testing.T, messages []protocol.ServerMessage) protocol.SfuConfigMessage {
	t.Helper()
	for i := len(messages) - 1; i >= 0; i-- {
		if config, ok := messages[i].(protocol.SfuConfigMessage); ok {
			return config
		}
	}
	t.Fatal("missing sfu-config")
	return protocol.SfuConfigMessage{}
}

func agoraMediaMessage(config protocol.SfuConfigMessage) protocol.SfuSignalMessage {
	return protocol.SfuSignalMessage{Type: "sfu-signal", Kind: "media", Revision: config.Revision,
		PublicationGeneration: config.PublicationGeneration, ConnectionID: config.ConnectionID,
		Media: &protocol.SfuMedia{Codec: "h264", Layers: []protocol.SfuLayer{{Width: 1280, Height: 720, Bitrate: 2_000_000}}}}
}

func TestAgoraRoomRetirementClearsPause(t *testing.T) {
	for _, tt := range []struct {
		name      string
		roomMedia bool
		retire    func(*router, string)
	}{
		{"stop", false, (*router).stopRoom},
		{"stop with room media", true, (*router).stopRoom},
		{"delete", false, (*router).deleteRoom},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newRouterHarness(t, routerHarnessOptions{capacity: 1, withSfu: true})
			defer h.close()
			relay, advance := signalTestAgora(t, h.media.FakeMedia, 1, false, nil)
			created := h.createRoom()
			host := h.connectHost(created, nil, "", "")
			roomID := created.RoomID
			h.locked(func() {
				h.router.sfu.agora = relay
				h.router.room(roomID).roomMedia = tt.roomMedia
				h.router.connectParticipant(host)
				h.router.setPaused(roomID, true)
				tt.retire(h.router, roomID)
			})
			// Reuse the room ID after the previous pause's picture withdrawal time.
			advance(4 * time.Minute)
			publication := sfu.ResourceFence{RoomID: roomID, ShareGeneration: "next-share", PublicationGeneration: "next-publication"}
			if _, err := relay.Host(publication, "host", agora.LevelRealtime); err != nil {
				t.Fatal(err)
			}
			viewer := sfu.SubscriptionFence{ResourceFence: publication, ViewerPeerID: "viewer", ConnectionID: "viewer-edge"}
			if config, err := relay.Viewer(viewer, viewer.ConnectionID); err != nil || config == nil {
				t.Fatalf("could not create the next Agora subscription: %v", err)
			}
			// Ten seconds of Host audio and Viewer video exceeds the one-minute budget.
			advance(10 * time.Second)
			if !relay.Exhausted() {
				t.Fatal("the next Agora subscription was billed as paused")
			}
		})
	}
}

func TestAgoraCarrierSelectionAndRenewal(t *testing.T) {
	for _, tt := range []struct {
		name, relay string
		level       protocol.Int
	}{
		{"server", protocol.RelayServer, 0},
		{"economy", protocol.RelayAgoraEconomy, 1},
		{"realtime", protocol.RelayAgoraRealtime, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newRouterHarness(t, routerHarnessOptions{capacity: 2, withSfu: true})
			defer h.close()
			relay, advance := signalTestAgora(t, h.media.FakeMedia, 100, false, nil)
			policy := protocol.RoutePolicy{Relay: tt.relay, SfuOnly: true}
			h.router.hooks.routePolicy = func(string) protocol.RoutePolicy { return policy }
			h.router.sfu.media, h.router.sfu.agora = relay, relay
			created := h.createRoom()
			host := h.connectHost(created, &policy, "", "")
			viewer := h.connectViewer(created, "first")
			h.complete(host)
			h.complete(viewer)
			prep := h.waitPreparedTransport(viewer.sessionID, "sfu")
			publisher := lastAgoraTestConfig(t, h.messages(host.sessionID))
			subscriber := lastAgoraTestConfig(t, h.messages(viewer.sessionID))
			if tt.level == 0 {
				if publisher.Agora != nil || subscriber.Agora != nil {
					t.Fatal("server relay unexpectedly issued Agora credentials")
				}
				return
			}
			if publisher.Agora == nil || subscriber.Agora == nil || publisher.Agora.UID != subscriber.Agora.PublisherUID ||
				publisher.Agora.UID == subscriber.Agora.UID || subscriber.Agora.AudienceLevel != tt.level ||
				publisher.Agora.Channel != subscriber.Agora.Channel || publisher.Agora.Encryption != subscriber.Agora.Encryption {
				t.Fatal("publisher and viewer configs do not describe an Agora channel at the chosen level")
			}
			data, _ := json.Marshal(subscriber)
			if _, err := protocol.DecodeServerMessage(data); err != nil {
				t.Fatal("Agora config did not meet the shared wire contract")
			}
			advance(time.Second)
			h.locked(func() {
				h.router.refreshSfu(host, int64(publisher.Revision))
				h.router.refreshSfu(viewer, int64(subscriber.Revision))
				for _, entry := range []struct {
					participant authenticatedRouteParticipant
					config      protocol.SfuConfigMessage
				}{{host, publisher}, {viewer, subscriber}} {
					latest := lastAgoraTestConfig(t, h.sent[entry.participant.sessionID])
					if latest.Agora == nil || latest.Agora.Token == entry.config.Agora.Token || latest.Agora.UID != entry.config.Agora.UID {
						t.Fatal("pending config was not renewed on the same Agora connection")
					}
					message := agoraMediaMessage(entry.config)
					for _, kind := range []string{"candidate", "description", "subscribe"} {
						message.Kind = kind
						message.Description = &protocol.SessionDescription{Type: "offer", SDP: "unexpected SDP"}
						h.router.handleSfuSignal(entry.participant, message)
					}
				}
				h.router.handleSfuSignal(host, agoraMediaMessage(publisher))
				rm, _ := h.router.rooms.Get(created.RoomID)
				fence := resourceFence(rm.pendingMedia.reservation.Publication)
				if !relay.HasPublication(fence, publisher.ConnectionID) || len(h.media.Created()) != 0 || rm.controller.Operation() == nil {
					t.Fatal("Agora media did not ready the facet independently of embedded WebRTC")
				}
				for _, session := range []string{host.sessionID, viewer.sessionID} {
					for _, message := range h.sent[session] {
						if _, ok := message.(protocol.SfuSignalMessage); ok {
							t.Fatal("Agora connection received embedded WebRTC signaling")
						}
					}
				}
			})
			h.routeReady(viewer, int64(prep.Revision))
			h.settle()
			h.locked(func() { policy.Relay = protocol.RelayServer })
			second := h.connectViewer(created, "second")
			h.complete(second)
			secondPrep := h.waitPreparedTransport(second.sessionID, "sfu")
			secondConfig := lastAgoraTestConfig(t, h.messages(second.sessionID))
			if secondConfig.Agora == nil || secondConfig.Agora.Channel != publisher.Agora.Channel ||
				secondConfig.Agora.AudienceLevel != tt.level || sfuConfigCount(h.messages(host.sessionID)) != 2 {
				t.Fatal("SFU reuse did not retain the existing Agora carrier")
			}
			h.routeReady(second, int64(secondPrep.Revision))
			h.settle()
			advance(time.Second)
			h.locked(func() {
				policy.Relay = tt.relay
				rm, _ := h.router.rooms.Get(created.RoomID)
				h.router.refreshSfu(second, int64(secondConfig.Revision))
				latest := lastAgoraTestConfig(t, h.sent[second.sessionID])
				if latest.Agora == nil || latest.Agora.Token == secondConfig.Agora.Token || latest.Agora.UID != secondConfig.Agora.UID {
					t.Fatal("active Agora config did not renew")
				}
				pub := rm.controller.Publication()
				fence := resourceFence(pub.Resource)
				relay.RetirePublication(fence, pub.ConnectionID)
				hostCount, viewerCount := sfuConfigCount(h.sent[host.sessionID]), sfuConfigCount(h.sent[second.sessionID])
				h.router.refreshSfu(host, int64(publisher.Revision))
				h.router.refreshSfu(second, int64(secondConfig.Revision))
				if sfuConfigCount(h.sent[host.sessionID]) != hostCount || sfuConfigCount(h.sent[second.sessionID]) != viewerCount || relay.Carries(fence, pub.ConnectionID) {
					t.Fatal("retired Agora connection emitted another config")
				}
			})
		})
	}
}

func TestReplacementShareSfuConfigUsesPrepareRevision(t *testing.T) {
	for _, carrier := range []string{protocol.RelayAgoraEconomy, protocol.RelayServer} {
		t.Run(carrier, func(t *testing.T) {
			h := newRouterHarness(t, routerHarnessOptions{capacity: 2, withSfu: true, fakeTimers: true})
			defer h.close()
			relay, _ := signalTestAgora(t, h.media.FakeMedia, 100, false, nil)
			policy := protocol.RoutePolicy{Relay: carrier}
			h.router.hooks.routePolicy = func(string) protocol.RoutePolicy { return policy }
			h.router.sfu.media, h.router.sfu.agora = relay, relay
			created := h.createRoom()
			host := h.connectHost(created, &policy, "", "")
			viewer := h.connectViewer(created, "first")
			h.complete(host)
			h.complete(viewer)
			oldPrepare := h.waitPreparedTransport(viewer.sessionID, "direct")
			h.routeReady(viewer, int64(oldPrepare.Revision))
			old := h.mustActiveEdge(created.RoomID, viewer.peerID)
			h.settle()

			const replacementGeneration = "replacement_generation_12345678"
			h.locked(func() {
				h.router.stopRoom(created.RoomID)
				h.router.hooks.shareGeneration = func(string) string { return replacementGeneration }
				policy.SfuOnly = true
				h.doComplete(host)
			})
			viewerPrepare := h.waitPreparedTransport(viewer.sessionID, "sfu")
			hostPrepare := h.waitPreparedTransport(host.sessionID, "sfu")
			publisher := lastAgoraTestConfig(t, h.messages(host.sessionID))
			subscriber := lastAgoraTestConfig(t, h.messages(viewer.sessionID))
			if viewerPrepare.Revision <= 1 || int64(viewerPrepare.Revision) <= old.revision ||
				hostPrepare.Revision != viewerPrepare.Revision || publisher.Revision != hostPrepare.Revision ||
				subscriber.Revision != viewerPrepare.Revision {
				t.Fatalf("stopped revision %d, Host prepare/config %d/%d, Viewer prepare/config %d/%d; want matching replacement revisions",
					old.revision, hostPrepare.Revision, publisher.Revision, viewerPrepare.Revision, subscriber.Revision)
			}
			wantAgora := carrier == protocol.RelayAgoraEconomy
			if (publisher.Agora != nil) != wantAgora || (subscriber.Agora != nil) != wantAgora {
				t.Fatalf("replacement configs must use %s", carrier)
			}
			fence := sfu.ResourceFence{RoomID: created.RoomID, ShareGeneration: replacementGeneration,
				PublicationGeneration: publisher.PublicationGeneration}
			h.locked(func() {
				media := agoraMediaMessage(publisher)
				if carrier == protocol.RelayServer {
					// Embedded SFU opens its publication on the Host's SDP offer.
					offer := media
					offer.Kind = "description"
					offer.Description = &protocol.SessionDescription{Type: "offer", SDP: "offer"}
					h.router.handleSfuSignal(host, offer)
				}
				h.router.handleSfuSignal(host, media)
				if !relay.HasPublication(fence, publisher.ConnectionID) {
					t.Fatal("Host signaling did not establish the replacement publication")
				}
			})
			h.routeReady(viewer, int64(subscriber.Revision))
			if active := h.mustActiveEdge(created.RoomID, viewer.peerID); active.upstream.Kind != "sfu" || active.connectionID != subscriber.ConnectionID {
				t.Fatalf("Viewer committed %+v; want SFU connection %s", active, subscriber.ConnectionID)
			}

			second := h.connectViewer(created, "second")
			h.complete(second)
			secondPrepare := h.waitPreparedTransport(second.sessionID, "sfu")
			secondConfig := lastAgoraTestConfig(t, h.messages(second.sessionID))
			if secondConfig.Revision != secondPrepare.Revision || secondConfig.Revision <= subscriber.Revision ||
				secondConfig.PublicationGeneration != publisher.PublicationGeneration || sfuConfigCount(h.messages(host.sessionID)) != 1 {
				t.Fatalf("second Viewer config revision %d, prepare revision %d; want a newer prepare on the same publication",
					secondConfig.Revision, secondPrepare.Revision)
			}
			h.routeReady(second, int64(secondConfig.Revision))
			if active := h.mustActiveEdge(created.RoomID, second.peerID); active.upstream.Kind != "sfu" || active.connectionID != secondConfig.ConnectionID {
				t.Fatalf("second Viewer committed %+v; want SFU connection %s", active, secondConfig.ConnectionID)
			}
		})
	}
}

func TestAgoraCandidateGating(t *testing.T) {
	h := newRouterHarness(t, routerHarnessOptions{capacity: 2, withSfu: true})
	defer h.close()
	relay, _ := signalTestAgora(t, h.media.FakeMedia, 100, false, nil)
	policy := protocol.RoutePolicy{Relay: protocol.RelayAgoraEconomy}
	h.router.hooks.routePolicy = func(string) protocol.RoutePolicy { return policy }
	h.router.sfu.agora, h.router.sfu.media = relay, relay
	created := h.createRoom()
	host := h.connectHost(created, &policy, "", "")
	viewer := h.connectViewer(created, "optional")
	h.complete(host)
	h.settle()
	h.locked(func() {
		rm, _ := h.router.rooms.Get(created.RoomID)
		for _, reason := range []route.DemandReason{route.DemandDirectConvergence, route.DemandQualityConvergence, route.DemandRootConvergence} {
			op := &route.OperationSnapshot{ChildPeerID: viewer.peerID, ChildSessionID: viewer.sessionID, Reason: reason}
			plan := route.CandidatePlan{Tuple: route.CandidateTuple{Kind: route.UpstreamSfu, Publication: route.PublicationCreate}}
			result := h.router.prepareCandidate(created.RoomID, rm, rm.controller, op, plan)
			if !result.denied || result.rejectionBucket != route.RejectionCandidateFailed || h.router.resourceWaiters.Has(created.RoomID) {
				t.Fatalf("%s did not skip the Agora candidate", reason)
			}
		}
	})
	preference := protocol.ViewerRouteSfu
	viewer.routePreference = &preference
	h.complete(viewer)
	prep := h.waitPreparedTransport(viewer.sessionID, "sfu")
	h.routeReady(viewer, int64(prep.Revision))
	h.settle()
	h.locked(func() {
		rm, _ := h.router.rooms.Get(created.RoomID)
		for _, reason := range []route.DemandReason{route.DemandQualityConvergence, route.DemandRootConvergence} {
			op := &route.OperationSnapshot{ChildPeerID: viewer.peerID, ChildSessionID: viewer.sessionID, Reason: reason}
			plan := route.CandidatePlan{Tuple: route.CandidateTuple{Kind: route.UpstreamSfu, Publication: route.PublicationReuse}}
			result := h.router.prepareCandidate(created.RoomID, rm, rm.controller, op, plan)
			if !result.denied || result.rejectionBucket != route.RejectionCandidateFailed || h.router.resourceWaiters.Has(created.RoomID) {
				t.Fatalf("%s did not skip the reused Agora candidate", reason)
			}
		}
	})
}

func TestAgoraQualityConvergenceContinuesToP2P(t *testing.T) {
	debug := captureRouteDebug(t)
	h := newRouterHarness(t, routerHarnessOptions{capacity: 2, withSfu: true, fakeTimers: true})
	defer h.close()
	relay, _ := signalTestAgora(t, h.media.FakeMedia, 100, false, nil)
	policy := protocol.RoutePolicy{Relay: protocol.RelayAgoraEconomy, TopologyOptimization: true}
	h.router.hooks.routePolicy = func(string) protocol.RoutePolicy { return policy }
	h.router.sfu.agora, h.router.sfu.media = relay, relay
	created := h.createRoom()
	host := h.connectHost(created, &policy, "", "")
	h.complete(host)
	viewers := []authenticatedRouteParticipant{h.connectViewer(created, "quality-a"), h.connectViewer(created, "quality-b")}
	for _, viewer := range viewers {
		h.complete(viewer)
		prepared := h.waitPreparedTransport(viewer.sessionID, "direct")
		h.routeReady(viewer, int64(prepared.Revision))
		h.settle()
	}
	h.locked(func() {
		rm, _ := h.router.rooms.Get(created.RoomID)
		for _, viewer := range viewers {
			edge := h.doMustEdge(created.RoomID, viewer.peerID)
			identity := "sender-" + viewer.peerID
			for i, state := range []route.SenderQualityState{route.SenderQualityHealthy, route.SenderQualityDegraded,
				route.SenderQualityDegraded, route.SenderQualityDegraded} {
				sample := int64(100 + i)
				result := rm.controller.ObserveSenderQualityEvidence(route.SenderQualityEvidenceInput{
					ParentPeerID: host.peerID, ParentSessionID: host.sessionID, ChildPeerID: viewer.peerID,
					RouteRevision: edge.revision, ConnectionID: edge.connectionID, SenderIdentity: &identity,
					SampleTimestampMs: &sample, State: state, AcceptedAtMs: h.router.now(),
				}, nil)
				if !result.Accepted {
					t.Fatal("sender evidence was rejected")
				}
			}
		}
		h.router.requestPump(created.RoomID)
	})
	h.settle()
	h.locked(func() {
		rm, _ := h.router.rooms.Get(created.RoomID)
		op := rm.controller.Operation()
		if op == nil || op.Current == nil || op.Reason != route.DemandQualityConvergence || !op.Current.Tuple.Regenerate ||
			op.Current.Tuple.Kind != route.UpstreamPeer || h.router.resourceWaiters.Has(created.RoomID) {
			t.Fatal("quality convergence did not advance directly to P2P regeneration")
		}
	})
	if !debug.calledWith(created.RoomID, "candidate-preparation-denied", map[string]any{"rejectionBucket": string(route.RejectionCandidateFailed)}) {
		t.Fatal("quality convergence did not skip the Agora candidate")
	}
}

func nextAgoraConfig(t *testing.T, client *testClient) protocol.SfuConfigMessage {
	t.Helper()
	decoded, err := protocol.DecodeServerMessage(client.next("sfu-config").raw)
	config, ok := decoded.(protocol.SfuConfigMessage)
	if err != nil || !ok || config.Agora == nil {
		t.Fatal("missing Agora configuration on the authenticated socket")
	}
	return config
}

func expectAgoraQuota(t *testing.T, host *testClient) {
	t.Helper()
	message, err := protocol.DecodeServerMessage(host.next("relay-quota").raw)
	if err != nil || message != (protocol.RelayQuotaMessage{Type: "relay-quota", Exhausted: true}) {
		t.Fatal("missing quota exhaustion notice")
	}
}

func TestAgoraMidShareExhaustionRetiresVideoAndReplans(t *testing.T) {
	for _, tt := range []struct {
		name                    string
		roomMedia, noP2P, force bool
	}{
		{name: "standard"},
		{name: "room media", roomMedia: true},
		{name: "P2P unavailable", noP2P: true},
		{name: "force relay", force: true},
		{name: "force relay with room media", roomMedia: true, force: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var signaling atomic.Pointer[Server]
			relay, advance := signalTestAgora(t, sfutest.New(), 1, false, func() {
				if s := signaling.Load(); s != nil {
					s.HandleAgoraExhausted()
				}
			})
			h := startHarness(t, harnessOptions{sfu: &SfuFallback{Media: relay, Agora: relay,
				Admission: sfu.NewAdmission(sfu.AdmissionOptions{IngressCapacity: 2, EgressCapacity: 8})}})
			signaling.Store(h.server)
			host, viewer := openClient(t, h), openClient(t, h)
			policy := protocol.RoutePolicy{Relay: protocol.RelayAgoraRealtime}
			preference := protocol.ViewerRouteSfu
			if tt.force {
				policy.SfuOnly = true
				policy.Relay = protocol.RelayAgoraEconomy
				preference = protocol.ViewerRouteAuto
			}
			if auth := authenticate(t, host, h.room, protocol.RoleHost, "agora_exhaustion_host", 2, testShareGeneration,
				presenceOptions{routePolicy: &policy}); auth.RoutePolicy != policy {
				t.Fatalf("authenticated policy = %+v; want %+v", auth.RoutePolicy, policy)
			}
			if tt.roomMedia {
				h.locked(func() {
					rm, _ := h.server.router.rooms.Get(h.room.RoomID)
					rm.roomMedia, rm.mediaGeneration = true, "room_media_12345678"
					rm.controller.SetVideoPublication(testShareGeneration, false, h.server.now())
				})
			}
			viewerID := authenticate(t, viewer, h.room, protocol.RoleViewer, "agora_exhaustion_viewer", 0, "", presenceOptions{routePreference: &preference})
			if tt.force {
				expectMatch(t, viewer.next("viewer-route-preference").raw, `{"preference":"auto","accepted":true}`)
				viewer.sendJSON(map[string]any{"type": "set-viewer-route-preference", "preference": "p2p"})
				expectMatch(t, viewer.next("viewer-route-preference").raw, `{"preference":"auto","accepted":false}`)
			}
			prepared := nextPreparedRoute(t, viewer)
			if prepared.Candidate.Transport != "sfu" {
				t.Fatal("first candidate did not use SFU")
			}
			publisher := nextAgoraConfig(t, host)
			_ = nextAgoraConfig(t, viewer)
			wire, _ := json.Marshal(agoraMediaMessage(publisher))
			host.sendText(string(wire))
			viewer.sendJSON(map[string]any{"type": "route-ready", "revision": prepared.Revision, "phase": "prepare"})
			_ = nextActiveRouteRevision(t, viewer, prepared.Revision)
			var fence sfu.ResourceFence
			h.locked(func() {
				rm, _ := h.server.router.rooms.Get(h.room.RoomID)
				fence = resourceFence(rm.controller.Publication().Resource)
				// The WebSocket input loops are independent. Settle the Host's
				// declaration under authority before advancing the fake meter.
				connected, _ := h.store.GetConnectedHost(h.room.RoomID)
				h.server.router.handleSfuSignal(authenticatedRouteParticipant{roomID: h.room.RoomID, role: protocol.RoleHost,
					peerID: connected.PeerID, sessionID: connected.SessionID}, agoraMediaMessage(publisher))
				if !relay.HasPublication(fence, publisher.ConnectionID) {
					t.Fatal("host media signal did not ready its Agora publication")
				}
			})
			advance(time.Minute)
			if !relay.Exhausted() {
				t.Fatal("meter did not exhaust during the share")
			}
			expectAgoraQuota(t, host)
			for _, client := range []*testClient{host, viewer} {
				message, err := protocol.DecodeServerMessage(client.next("route-policy").raw)
				updated, ok := message.(protocol.RoutePolicyMessage)
				if err != nil || !ok || !updated.RoutePolicy.PeerOnly || updated.RoutePolicy.SfuOnly || updated.RoutePolicy.Relay != policy.Relay {
					t.Fatalf("quota recovery policy = %+v, %v", updated, err)
				}
			}
			for {
				message, err := protocol.DecodeServerMessage(host.next("route-update").raw)
				if err != nil {
					t.Fatal(err)
				}
				if active, ok := message.(protocol.RouteUpdateActiveMessage); ok && int64(active.Revision) > prepared.Revision {
					if active.Assignment.SfuPublicationGeneration != nil {
						t.Fatal("host retained Agora publication in the active assignment")
					}
					break
				}
			}
			h.locked(func() {
				rm, _ := h.server.router.rooms.Get(h.room.RoomID)
				settings, _ := rm.endpointSettings.Get(viewerID.PeerID)
				if rm.controller.AllowsViewerRoutePreference(protocol.ViewerRouteSfu) || settings.preference != protocol.ViewerRouteAuto ||
					h.server.routePolicyOf(h.room.RoomID) != policy || relay.Carries(fence, publisher.ConnectionID) {
					t.Fatal("quota recovery did not retire the Agora picture and preserve the requested policy")
				}
				if !tt.roomMedia && rm.controller.Publication() != nil {
					t.Fatal("standard SFU retained the Host publication")
				}
			})
			replacement := nextPreparedRoute(t, viewer)
			if replacement.Candidate.Transport != "direct" {
				t.Fatal("quota recovery did not prepare a P2P replacement")
			}
			if tt.noP2P {
				viewer.sendJSON(map[string]any{"type": "route-failed", "revision": replacement.Revision, "phase": "prepare",
					"connectionId": replacement.Candidate.ConnectionID})
				for {
					message, err := protocol.DecodeServerMessage(viewer.next("route-status").raw)
					status, ok := message.(protocol.RouteStatusMessage)
					if err != nil || !ok || status.Reason == "sfu-admission" {
						t.Fatal("quota recovery entered an SFU admission wait")
					}
					if status.State == "failed" && status.Reason == "route-exhausted" {
						break
					}
				}
			} else {
				viewer.sendJSON(map[string]any{"type": "route-ready", "revision": replacement.Revision, "phase": "prepare"})
				if active := nextActiveRouteRevision(t, viewer, replacement.Revision); active.Assignment.Upstream.Kind != "peer" {
					t.Fatal("quota recovery did not commit P2P")
				}
			}
			h.server.HandleAgoraExhausted()
			if _, duplicate := host.tryNext("relay-quota", 20*time.Millisecond); duplicate {
				t.Fatal("repeated exhaustion sent a duplicate notice")
			}
			if tt.force && tt.roomMedia {
				host.sendJSON(map[string]any{"type": "stop-sharing", "shareGeneration": testShareGeneration})
				viewer.next("sharing-stopped")
				h.locked(func() {
					rm, _ := h.server.router.rooms.Get(h.room.RoomID)
					if !rm.controller.AllowsViewerRoutePreference(protocol.ViewerRouteSfu) {
						t.Fatal("stopped share left the retained room on the exhausted policy")
					}
				})
			}
		})
	}
}

func TestAgoraPreShareQuotaAndPrivacy(t *testing.T) {
	relay, advance := signalTestAgora(t, sfutest.New(), 1, false, nil)
	// Spend the test relay's budget before it is wired to a signaling server.
	fence := sfu.ResourceFence{RoomID: "previous", ShareGeneration: "previous", PublicationGeneration: "previous"}
	if _, err := relay.Host(fence, "previous", agora.LevelEconomy); err != nil {
		t.Fatal(err)
	}
	advance(time.Minute)
	relay.RetirePublication(fence, "previous")
	h := startHarness(t, harnessOptions{sfu: &SfuFallback{Media: relay, Agora: relay,
		Admission: sfu.NewAdmission(sfu.AdmissionOptions{IngressCapacity: 1, EgressCapacity: 4})}})
	host := openClient(t, h)
	hostID := "agora_pre_share_host"
	authenticate(t, host, h.room, protocol.RoleHost, hostID, -1, "", presenceOptions{roomSession: true, roomOnly: true})
	policy := protocol.RoutePolicy{SfuOnly: true, Relay: protocol.RelayAgoraEconomy}
	host.sendJSON(map[string]any{"type": "start-sharing", "shareGeneration": testShareGeneration,
		"qualitySettings": protocol.DefaultQualitySettings, "routePolicy": policy, "sharingPaused": false})
	want := protocol.RoutePolicy{PeerOnly: true, Relay: protocol.RelayAgoraEconomy}
	message, err := protocol.DecodeServerMessage(host.next("sharing-started").raw)
	if started, ok := message.(protocol.SharingStartedMessage); err != nil || !ok || started.RoutePolicy != want {
		t.Fatalf("pre-exhausted share policy = %+v, %v; want %+v", started.RoutePolicy, err, want)
	}
	expectAgoraQuota(t, host)
	h.locked(func() {
		rm, _ := h.server.router.rooms.Get(h.room.RoomID)
		if rm.controller.AllowsViewerRoutePreference(protocol.ViewerRouteSfu) || h.server.routePolicyOf(h.room.RoomID) != policy {
			t.Fatal("pre-exhausted share did not start P2P-only")
		}
		if resolved := h.server.configuredRoutePolicy(protocol.RoutePolicy{PeerOnly: true, Relay: protocol.RelayAgoraRealtime}); !resolved.PeerOnly || resolved.Relay != protocol.RelayServer {
			t.Fatal("privacy mode kept an Agora relay")
		}
	})
	advance(31 * 24 * time.Hour)
	if relay.Exhausted() {
		t.Fatal("meter did not reset at the next month")
	}
	replacement := openClient(t, h)
	if auth := authenticate(t, replacement, h.room, protocol.RoleHost, hostID, -1, testShareGeneration,
		presenceOptions{roomSession: true}); auth.RoutePolicy != want {
		t.Fatalf("reconnected Host policy = %+v; want %+v", auth.RoutePolicy, want)
	}
	expectAgoraQuota(t, replacement)
	viewer := openClient(t, h)
	preference := protocol.ViewerRouteSfu
	if auth := authenticate(t, viewer, h.room, protocol.RoleViewer, "agora_pre_share_viewer", 0, "",
		presenceOptions{routePreference: &preference}); auth.RoutePolicy != want {
		t.Fatalf("joining Viewer policy = %+v; want %+v", auth.RoutePolicy, want)
	}
	if prepared := nextPreparedRoute(t, viewer); prepared.Candidate.Transport != "direct" {
		t.Fatal("Host reconnect reenabled Agora in the exhausted share")
	}
}

func TestForceRelayStartsShareOnEmbeddedSfu(t *testing.T) {
	relay, _ := signalTestAgora(t, sfutest.New(), 100, false, nil)
	h := startHarness(t, harnessOptions{natPredictionEnabled: true, sfu: &SfuFallback{Media: relay, Agora: relay,
		Admission: sfu.NewAdmission(sfu.AdmissionOptions{IngressCapacity: 1, EgressCapacity: 4})}})
	host, viewer := openClient(t, h), openClient(t, h)
	authenticate(t, host, h.room, protocol.RoleHost, "force-relay-host", -1, "", presenceOptions{roomOnly: true, roomSession: true})
	preference := protocol.ViewerRoutePeer
	authenticate(t, viewer, h.room, protocol.RoleViewer, "force-relay-viewer", 0, "", presenceOptions{routePreference: &preference})
	expectMatch(t, viewer.next("viewer-route-preference").raw, `{"preference":"p2p","accepted":true}`)
	policy := protocol.RoutePolicy{SfuOnly: true, Relay: protocol.RelayServer, TopologyOptimization: true, NatPrediction: true}
	host.sendJSON(map[string]any{"type": "start-sharing", "shareGeneration": testShareGeneration, "routePolicy": policy})
	expectMatch(t, host.next("sharing-started").raw, `{"routePolicy":{"peerOnly":false,"sfuOnly":true,"topologyOptimization":false,"natPrediction":false,"relay":"server"}}`)
	expectMatch(t, viewer.next("viewer-route-preference").raw, `{"preference":"auto","accepted":true}`)
	prepared := nextPreparedRoute(t, viewer)
	if prepared.Candidate.Transport != "sfu" {
		t.Fatal("forced server relay did not prepare SFU first")
	}
	for _, client := range []*testClient{host, viewer} {
		message, err := protocol.DecodeServerMessage(client.next("sfu-config").raw)
		if config, ok := message.(protocol.SfuConfigMessage); err != nil || !ok || config.Agora != nil {
			t.Fatal("did not receive embedded SFU config")
		}
	}
	viewer.sendJSON(map[string]any{"type": "route-ready", "revision": prepared.Revision, "phase": "prepare"})
	if active := nextActiveRouteRevision(t, viewer, prepared.Revision); active.Assignment.Upstream.Kind != "sfu" {
		t.Fatal("forced server relay did not commit SFU")
	}
}

func TestAgoraCredentialFailureSkipsToNextP2PParent(t *testing.T) {
	debug := captureRouteDebug(t)
	h := newRouterHarness(t, routerHarnessOptions{capacity: 3, withSfu: true, fakeTimers: true})
	defer h.close()
	relay, _ := signalTestAgora(t, h.media.FakeMedia, 100, true, nil)
	policy := protocol.RoutePolicy{Relay: protocol.RelayAgoraEconomy}
	h.router.sfu.media, h.router.sfu.agora = relay, relay
	h.router.hooks.routePolicy = func(string) protocol.RoutePolicy { return policy }
	created := h.createRoom()
	host := h.connectHost(created, &policy, "", "")
	parent := h.connectViewer(created, "other-parent")
	h.complete(host)
	h.complete(parent)
	first := h.waitPrepared(parent.sessionID)
	h.locked(func() {
		h.doRelay(parent, 1)
		h.doReady(parent, int64(first.Revision))
	})
	viewer := h.connectViewer(created, "needs-fallback")
	h.complete(viewer)
	direct := h.waitPrepared(viewer.sessionID)
	if direct.Assignment.Upstream != protocol.PeerUpstream(host.peerID) {
		t.Fatal("expected Host to be the first P2P candidate")
	}
	startedAt := h.clock.now()
	h.clock.advance(5_000)
	replacement := h.waitPreparedAbove(viewer.sessionID, int64(direct.Revision))
	if replacement.Assignment.Upstream != protocol.PeerUpstream(parent.peerID) || h.clock.now()-startedAt >= 20_000 {
		t.Fatal("unavailable Agora candidate blocked the next P2P parent")
	}
	if !debug.calledWith(created.RoomID, "candidate-preparation-denied", map[string]any{"rejectionBucket": string(route.RejectionCandidateFailed)}) {
		t.Fatal("the route did not skip a credential failure as a failed candidate")
	}
	h.locked(func() {
		if h.router.resourceWaiters.Has(created.RoomID) || sfuConfigCount(h.sent[viewer.sessionID]) != 0 {
			t.Fatal("credential failure left an admission waiter or sent a broken config")
		}
	})
	for _, message := range h.messages(viewer.sessionID) {
		if status, ok := message.(protocol.RouteStatusMessage); ok && status.Reason == "sfu-admission" {
			t.Fatal("credential failure was reported as an admission wait")
		}
	}
}

func TestAgoraRetiresLastViewerPublication(t *testing.T) {
	for _, roomMedia := range []bool{false, true} {
		mode := "standard"
		if roomMedia {
			mode = "room media"
		}
		for _, reason := range []string{"departure", "P2P replacement"} {
			t.Run(mode+"/"+reason, func(t *testing.T) {
				h := newRouterHarness(t, routerHarnessOptions{capacity: 2, withSfu: true})
				defer h.close()
				relay, _ := signalTestAgora(t, h.media.FakeMedia, 100, false, nil)
				policy := protocol.RoutePolicy{Relay: protocol.RelayAgoraEconomy}
				h.router.hooks.routePolicy = func(string) protocol.RoutePolicy { return policy }
				h.router.sfu.media, h.router.sfu.agora = relay, relay
				created := h.createRoom()
				host := h.connectHost(created, &policy, "", "")
				viewer := h.connectViewer(created, "last-viewer")
				preference := protocol.ViewerRouteSfu
				viewer.routePreference = &preference
				h.locked(func() {
					if roomMedia {
						rm := h.router.room(created.RoomID)
						rm.roomMedia, rm.mediaGeneration = true, "room_media_12345678"
					}
					h.doComplete(host)
					h.doComplete(viewer)
				})
				prepared := h.waitPreparedTransport(viewer.sessionID, "sfu")
				publisher := lastAgoraTestConfig(t, h.messages(host.sessionID))
				h.locked(func() { h.router.handleSfuSignal(host, agoraMediaMessage(publisher)) })
				h.routeReady(viewer, int64(prepared.Revision))
				h.settle()
				var fence sfu.ResourceFence
				h.locked(func() {
					rm, _ := h.router.rooms.Get(created.RoomID)
					fence = resourceFence(rm.controller.Publication().Resource)
					if !relay.Carries(fence, publisher.ConnectionID) {
						t.Fatal("missing live Agora publication")
					}
					if reason == "departure" {
						h.doDisconnect(viewer)
						h.router.removeViewer(created.RoomID, viewer.peerID)
					} else {
						h.router.setViewerRoutePreference(viewer, protocol.ViewerRoutePeer)
					}
				})
				if reason == "P2P replacement" {
					replacement := h.waitPreparedAbove(viewer.sessionID, int64(prepared.Revision))
					if replacement.Candidate.Transport != "direct" {
						t.Fatal("viewer did not prepare P2P")
					}
					h.routeReady(viewer, int64(replacement.Revision))
				}
				h.settle()
				if relay.Carries(fence, publisher.ConnectionID) {
					t.Fatal("Host Agora metering continued after the last viewer left")
				}
				if active, ok := h.activeAfter(host.sessionID, int64(prepared.Revision)); !ok || active.Assignment.SfuPublicationGeneration != nil {
					t.Fatal("Host was not told to leave Agora")
				}
			})
		}
	}
}

func TestAgoraRoomVideoAttachmentSettlesAndKeepsVoiceAdmission(t *testing.T) {
	for _, mode := range []string{"ready", "credential failure"} {
		t.Run(mode, func(t *testing.T) {
			h := newRouterHarness(t, routerHarnessOptions{capacity: 1, withSfu: true, fakeTimers: true})
			defer h.close()
			created := h.createRoom()
			host, first, second := h.establishSfuRoom(created)
			h.settle()
			relay, advance := signalTestAgora(t, h.media.FakeMedia, 100, mode == "credential failure", nil)
			const generation = "agora_room_video_123456"
			var original sfu.ResourceFence
			startedAt := h.clock.now()
			var child, retained authenticatedRouteParticipant
			var connectionID string
			h.locked(func() {
				rm, _ := h.router.rooms.Get(created.RoomID)
				original = resourceFence(rm.controller.Publication().Resource)
				rm.roomMedia, rm.mediaGeneration = true, original.ShareGeneration
				rm.controller.SetVideoPublication("", false, h.router.now())
				h.router.hooks.routePolicy = func(string) protocol.RoutePolicy { return protocol.RoutePolicy{Relay: protocol.RelayAgoraEconomy} }
				h.router.sfu.media, h.router.sfu.agora = relay, relay
				clear(h.sent)
				h.router.setVideoPublication(created.RoomID, generation, false)
			})
			h.settle()
			h.locked(func() {
				rm, _ := h.router.rooms.Get(created.RoomID)
				if !h.admission.HasPublication(original) || h.router.resourceWaiters.Has(created.RoomID) {
					t.Fatal("attachment disrupted existing admission or waited for resources")
				}
				op := rm.controller.Operation()
				if mode == "credential failure" {
					if op != nil || h.clock.now() != startedAt || sfuConfigCount(h.sent[host.sessionID]) != 0 {
						t.Fatalf("credential failure left operation active=%t at %d (started at %d)", op != nil, h.clock.now(), startedAt)
					}
					return
				}
				if op == nil || op.Current == nil || op.Reason != route.DemandPublicationAttach {
					t.Fatal("expected pending room video attachment")
				}
				child = first
				retained = second
				if op.ChildPeerID == second.peerID {
					child, retained = second, first
				}
				publisher := lastAgoraTestConfig(t, h.sent[host.sessionID])
				connectionID = publisher.ConnectionID
				subscriber := lastAgoraTestConfig(t, h.sent[child.sessionID])
				advance(time.Second)
				h.router.refreshSfu(child, op.Current.Revision)
				h.router.refreshSfu(host, op.Current.Revision)
				fresh := lastAgoraTestConfig(t, h.sent[child.sessionID])
				freshHost := lastAgoraTestConfig(t, h.sent[host.sessionID])
				if fresh.Agora == nil || fresh.Agora.Token == subscriber.Agora.Token || fresh.ConnectionID != subscriber.ConnectionID ||
					freshHost.Agora == nil || freshHost.Agora.Token == publisher.Agora.Token || freshHost.Revision != publisher.Revision {
					t.Fatal("pending room video credentials did not renew on their prepare revision")
				}
				h.router.handleSfuSignal(host, agoraMediaMessage(publisher))
				if !relay.HasPublication(original, publisher.ConnectionID) || len(h.media.Created()) != 0 {
					t.Fatal("room video media signal reached the embedded runtime")
				}
				h.doReady(child, op.Current.Revision)
			})
			if mode == "credential failure" {
				return
			}
			h.settle()
			h.locked(func() {
				rm, _ := h.router.rooms.Get(created.RoomID)
				snapshot := rm.controller.Snapshot()
				if op := snapshot.Operation; op == nil || op.Current == nil || op.ChildPeerID != retained.peerID {
					t.Fatal("expected another viewer's pending room video attachment")
				}
				h.router.refreshSfu(host, snapshot.Revision)
				if fresh := lastAgoraTestConfig(t, h.sent[host.sessionID]); fresh.Agora == nil || int64(fresh.Revision) != snapshot.Revision {
					t.Fatal("active publisher renewed on another viewer's prepare revision")
				}
				// Keep the second room edge voice-only while the picture viewer leaves.
				h.router.setPaused(created.RoomID, true)
				h.doDisconnect(child)
				h.router.removeViewer(created.RoomID, child.peerID)
			})
			h.settle()
			h.locked(func() {
				rm, _ := h.router.rooms.Get(created.RoomID)
				edge, ok := rm.controller.Snapshot().UpstreamByViewer.Get(retained.peerID)
				if !ok || !edge.PhysicalActive || !h.admission.HasSubscription(subscriptionFence(edge.Resource)) ||
					!h.admission.HasPublication(original) || relay.Carries(original, connectionID) {
					t.Fatal("last picture viewer departure did not retire Agora while retaining voice admission")
				}
			})
		})
	}
}

func TestAgoraOversizedPictureRejectedImmediately(t *testing.T) {
	oversized := func(config protocol.SfuConfigMessage) protocol.SfuSignalMessage {
		msg := agoraMediaMessage(config)
		msg.Media.Layers = []protocol.SfuLayer{{Width: 2560, Height: 1440, Bitrate: 8_000_000}}
		return msg
	}

	t.Run("pending create", func(t *testing.T) {
		h := newRouterHarness(t, routerHarnessOptions{capacity: 1, withSfu: true, fakeTimers: true})
		defer h.close()
		relay, _ := signalTestAgora(t, h.media.FakeMedia, 100, false, nil)
		policy := protocol.RoutePolicy{Relay: protocol.RelayAgoraEconomy, SfuOnly: true}
		h.router.hooks.routePolicy = func(string) protocol.RoutePolicy { return policy }
		h.router.sfu.media, h.router.sfu.agora = relay, relay
		created := h.createRoom()
		host := h.connectHost(created, &policy, "", "")
		viewer := h.connectViewer(created, "viewer")
		h.complete(host)
		h.complete(viewer)
		h.waitPreparedTransport(viewer.sessionID, "sfu")
		publisher := lastAgoraTestConfig(t, h.messages(host.sessionID))
		rejectedAt := h.clock.now()
		h.locked(func() { h.router.handleSfuSignal(host, oversized(publisher)) })
		h.settle()
		h.locked(func() {
			rm, _ := h.router.rooms.Get(created.RoomID)
			if rm.controller.Operation() != nil || h.clock.now() != rejectedAt {
				t.Fatalf("oversized pending publish left operation active=%t at %d (rejected %d)",
					rm.controller.Operation() != nil, h.clock.now(), rejectedAt)
			}
			fence := sfu.ResourceFence{RoomID: created.RoomID, ShareGeneration: h.router.hooks.shareGeneration(created.RoomID), PublicationGeneration: publisher.PublicationGeneration}
			if relay.HasPublication(fence, publisher.ConnectionID) || relay.Carries(fence, publisher.ConnectionID) {
				t.Fatal("oversized pending publish stayed carried or ready on Agora")
			}
		})
	})

	t.Run("active standard publication", func(t *testing.T) {
		h := newRouterHarness(t, routerHarnessOptions{capacity: 1, withSfu: true, fakeTimers: true})
		defer h.close()
		relay, _ := signalTestAgora(t, h.media.FakeMedia, 100, false, nil)
		policy := protocol.RoutePolicy{Relay: protocol.RelayAgoraEconomy, SfuOnly: true}
		h.router.hooks.routePolicy = func(string) protocol.RoutePolicy { return policy }
		h.router.sfu.media, h.router.sfu.agora = relay, relay
		created := h.createRoom()
		host := h.connectHost(created, &policy, "", "")
		viewer := h.connectViewer(created, "viewer")
		h.complete(host)
		h.complete(viewer)
		prepared := h.waitPreparedTransport(viewer.sessionID, "sfu")
		publisher := lastAgoraTestConfig(t, h.messages(host.sessionID))
		h.locked(func() { h.router.handleSfuSignal(host, agoraMediaMessage(publisher)) })
		h.routeReady(viewer, int64(prepared.Revision))
		h.settle()
		var fence sfu.ResourceFence
		var committedRevision int64
		h.locked(func() {
			rm, _ := h.router.rooms.Get(created.RoomID)
			fence = resourceFence(rm.controller.Publication().Resource)
			committedRevision = rm.controller.Revision()
			if !relay.Carries(fence, publisher.ConnectionID) {
				t.Fatal("expected active Agora publication")
			}
			h.router.handleSfuSignal(host, oversized(publisher))
		})
		h.settle()
		if relay.Carries(fence, publisher.ConnectionID) {
			t.Fatal("oversized active media update did not retire Agora publication")
		}
		if active, ok := h.activeAfter(host.sessionID, committedRevision); !ok || active.Assignment.SfuPublicationGeneration != nil {
			t.Fatal("Host was not told to leave Agora after oversized update")
		}
	})

	t.Run("room media pending attach", func(t *testing.T) {
		h := newRouterHarness(t, routerHarnessOptions{capacity: 1, withSfu: true, fakeTimers: true})
		defer h.close()
		created := h.createRoom()
		host, _, _ := h.establishSfuRoom(created)
		h.settle()
		relay, _ := signalTestAgora(t, h.media.FakeMedia, 100, false, nil)
		var original sfu.ResourceFence
		startedAt := h.clock.now()
		h.locked(func() {
			rm, _ := h.router.rooms.Get(created.RoomID)
			original = resourceFence(rm.controller.Publication().Resource)
			rm.roomMedia, rm.mediaGeneration = true, original.ShareGeneration
			rm.controller.SetVideoPublication("", false, h.router.now())
			h.router.hooks.routePolicy = func(string) protocol.RoutePolicy { return protocol.RoutePolicy{Relay: protocol.RelayAgoraEconomy} }
			h.router.sfu.media, h.router.sfu.agora = relay, relay
			clear(h.sent)
			h.router.setVideoPublication(created.RoomID, "agora_oversize_attach1", false)
		})
		h.settle()
		var publisher protocol.SfuConfigMessage
		h.locked(func() {
			publisher = lastAgoraTestConfig(t, h.sent[host.sessionID])
			h.router.handleSfuSignal(host, oversized(publisher))
		})
		h.settle()
		h.locked(func() {
			rm, _ := h.router.rooms.Get(created.RoomID)
			if !h.admission.HasPublication(original) {
				t.Fatal("oversized room video attach broke voice admission")
			}
			if relay.Carries(original, publisher.ConnectionID) || relay.HasPublication(original, publisher.ConnectionID) {
				t.Fatal("oversized room video attach remained carried on Agora")
			}
			if h.clock.now() != startedAt || rm.controller.Publication().ConnectionID == publisher.ConnectionID {
				t.Fatal("oversized room video attach did not advance video connection fence immediately")
			}
		})
	})
}

func decodeRelayUsage(t *testing.T, in inbound) protocol.RelayUsageMessage {
	t.Helper()
	message, err := protocol.DecodeServerMessage(in.raw)
	usage, ok := message.(protocol.RelayUsageMessage)
	if err != nil || !ok {
		t.Fatal("missing relay-usage message")
	}
	return usage
}

func TestAgoraUsageIsHostOnlyAndTracksTheShare(t *testing.T) {
	relay, advance := signalTestAgora(t, sfutest.New(), 100, false, nil)
	h := startHarness(t, harnessOptions{sfu: &SfuFallback{Media: relay, Agora: relay,
		Admission: sfu.NewAdmission(sfu.AdmissionOptions{IngressCapacity: 2, EgressCapacity: 8})}})
	host := openClient(t, h)
	authenticate(t, host, h.room, protocol.RoleHost, "usage_host", 2, testShareGeneration, presenceOptions{})
	initial := decodeRelayUsage(t, host.next("relay-usage"))
	if initial.Month != "2026-12" || initial.UsedSeconds != 0 || initial.BudgetSeconds != 6000 ||
		initial.ShareSeconds != 0 || initial.Exhausted || initial.Unavailable {
		t.Fatalf("initial usage = %+v", initial)
	}
	viewer := openClient(t, h)
	authenticate(t, viewer, h.room, protocol.RoleViewer, "usage_viewer", 0, "", presenceOptions{})
	if _, ok := viewer.tryNext("relay-usage", 150*time.Millisecond); ok {
		t.Fatal("a Viewer received quota usage")
	}
	fence := sfu.ResourceFence{RoomID: h.room.RoomID, ShareGeneration: testShareGeneration,
		PublicationGeneration: "usage_publication_1"}
	if _, err := relay.Host(fence, "usage_host", agora.LevelEconomy); err != nil {
		t.Fatal(err)
	}
	subscription := sfu.SubscriptionFence{ResourceFence: fence, ViewerPeerID: "usage_viewer", ConnectionID: "usage_edge"}
	if _, err := relay.Viewer(subscription, "usage_edge"); err != nil {
		t.Fatal(err)
	}
	advance(30 * time.Second)
	h.locked(func() { h.server.pushRelayUsage() })
	usage := decodeRelayUsage(t, host.next("relay-usage"))
	wantSeconds := protocol.Int(math.Ceil(30 * (1 + 4.57)))
	if usage.ShareSeconds != wantSeconds || usage.UsedSeconds != wantSeconds {
		t.Fatalf("share usage = %+v; want %d seconds", usage, wantSeconds)
	}
	if _, err := relay.CorrectRemaining(usage.Month, 65); err != nil {
		t.Fatal(err)
	}
	h.locked(func() { h.server.pushRelayUsage() })
	usage = decodeRelayUsage(t, host.next("relay-usage"))
	if usage.UsedSeconds != 35*60 || usage.ShareSeconds != wantSeconds {
		t.Fatalf("corrected host snapshot = %+v", usage)
	}
	if _, ok := viewer.tryNext("relay-usage", 150*time.Millisecond); ok {
		t.Fatal("a Viewer received the corrected quota")
	}
	// Stopping forces the final snapshot even when the numbers did not change.
	h.locked(func() { h.server.stopSharing(h.room.RoomID) })
	final := decodeRelayUsage(t, host.next("relay-usage"))
	if final.ShareSeconds != usage.ShareSeconds || final.Month != usage.Month {
		t.Fatalf("stop snapshot = %+v; want %+v", final, usage)
	}
}
