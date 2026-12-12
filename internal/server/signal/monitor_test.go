package signal

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/monitor"
	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
	"github.com/TNTcraftHIM/Piik/internal/server/route"
	"github.com/TNTcraftHIM/Piik/internal/server/sfu"
	"github.com/TNTcraftHIM/Piik/internal/server/sfu/sfutest"
)

func monitorHarness(t *testing.T, options harnessOptions) (*harness, *clock, func() []monitor.Event) {
	t.Helper()
	var events []monitor.Event
	clock := newClock(10_000)
	options.now = clock.now
	options.monitor = func(event monitor.Event) { events = append(events, event) }
	h := startHarness(t, options)
	return h, clock, func() (snapshot []monitor.Event) {
		h.locked(func() { snapshot = slices.Clone(events) })
		return snapshot
	}
}

func assertMonitorEvents(t *testing.T, got, want []monitor.Event) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("monitor events = %+v\nwant %+v", got, want)
	}
}

func readyMonitorRoute(t *testing.T, viewer *testClient, prepared routeUpdate) {
	t.Helper()
	viewer.sendJSON(map[string]any{"type": "route-ready", "phase": "prepare", "revision": prepared.Revision})
	nextActiveRouteRevision(t, viewer, prepared.Revision)
}

func failMonitorRoute(viewer *testClient, phase string, revision int64, connectionID string) {
	viewer.sendJSON(map[string]any{"type": "route-failed", "phase": phase,
		"revision": revision, "connectionId": connectionID})
}

func TestShareStartFailureRequiresHostAndLimitsEachSession(t *testing.T) {
	h, clock, events := monitorHarness(t, harnessOptions{})
	report := map[string]any{"type": "share-start-failure", "category": "capture-denied", "captureMode": "app"}
	guest := openClient(t, h)
	guest.sendJSON(report)
	expectMatch(t, guest.next("error").raw, `{"code":"AUTH_REQUIRED"}`)
	viewer := openClient(t, h)
	authenticate(t, viewer, h.room, protocol.RoleViewer, "monitor-viewer", 0, "", presenceOptions{})
	viewer.sendJSON(report)
	expectMatch(t, viewer.next("error").raw, `{"code":"FORBIDDEN"}`)
	assertMonitorEvents(t, events(), nil)

	connect := func() *testClient {
		host := openClient(t, h)
		authenticate(t, host, h.room, protocol.RoleHost, "monitor-host", 1, "", presenceOptions{roomSession: true, roomOnly: true})
		return host
	}
	host := connect()
	failure := func() monitor.Event {
		return monitor.Event{Type: monitor.HostShareFailed, RoomID: h.room.RoomID, TSMS: clock.now(),
			Reason: "capture-denied", CaptureMode: "app"}
	}
	var want []monitor.Event
	for i := range 21 {
		host.sendJSON(report)
		host.sendJSON(map[string]any{"type": "share-start-failure", "category": "publish-failed"})
		host.sendJSON(map[string]any{"type": "signaling-challenge", "sequence": i + 1})
		host.next("signaling-challenge-response")
		if i < 20 {
			want = append(want, failure())
		}
		if i == 0 {
			clock.advance(9_999)
			host.sendJSON(report)
			host.sendJSON(map[string]any{"type": "subscribe-room-interactions"})
			host.next("room-interactions-ready")
			clock.advance(1)
		} else {
			clock.advance(10_000)
		}
	}
	if _, ok := host.tryNext("error", 0); ok {
		t.Fatal("rate-limited reports should be silent")
	}
	assertMonitorEvents(t, events(), want)
	h.closeClient(host)
	host = connect()
	host.sendJSON(report)
	host.sendJSON(map[string]any{"type": "signaling-challenge", "sequence": 1})
	host.next("signaling-challenge-response")
	assertMonitorEvents(t, events(), append(want, failure()))
}

func TestMonitorCaptureModeOnAuthenticationAndRejectedStart(t *testing.T) {
	h, _, events := monitorHarness(t, harnessOptions{})
	host := openClient(t, h)
	host.sendJSON(map[string]any{
		"type": "authenticate", "protocol": protocol.SignalingProtocol, "role": "host",
		"roomId": h.room.RoomID, "token": h.room.HostToken, "clientId": "monitor-host",
		"roomSession": true, "shareGeneration": testShareGeneration, "captureMode": "browser",
	})
	host.next("authenticated")
	host.sendJSON(map[string]any{"type": "start-sharing", "shareGeneration": testShareGeneration,
		"routePolicy": protocol.DefaultRoutePolicy, "captureMode": "app"})
	host.next("sharing-start-failed")
	host.sendJSON(map[string]any{"type": "share-start-failure", "category": "publish-failed"})
	host.sendJSON(map[string]any{"type": "signaling-challenge", "sequence": 1})
	host.next("signaling-challenge-response")
	got := events()
	if len(got) != 2 || got[0].Type != monitor.HostShareStarted || got[0].CaptureMode != "browser" ||
		got[1].Type != monitor.HostShareFailed || got[1].Reason != "publish-failed" || got[1].CaptureMode != "" {
		t.Fatalf("unexpected capture events %+v", got)
	}
}

func TestShareMonitorLifecycle(t *testing.T) {
	h, clock, events := monitorHarness(t, harnessOptions{})
	const first = "private_share_generation_first"
	const second = "private_share_generation_second"
	host := openClient(t, h)
	authenticate(t, host, h.room, protocol.RoleHost, "monitor-host", 1, "",
		presenceOptions{roomSession: true, roomOnly: true})
	start := func(generation, reply string) {
		host.sendJSON(map[string]any{"type": "start-sharing", "shareGeneration": generation,
			"routePolicy": protocol.RoutePolicy{PeerOnly: true}})
		host.next(reply)
	}
	start(first, "sharing-started")
	start(first, "sharing-start-failed")
	h.closeClient(host)
	host = openClient(t, h)
	authenticate(t, host, h.room, protocol.RoleHost, "monitor-host", 1, first, presenceOptions{roomSession: true})
	viewer := openClient(t, h)
	authenticate(t, viewer, h.room, protocol.RoleViewer, "monitor-viewer", 0, "", presenceOptions{})
	nextPreparedRoute(t, viewer)
	clock.advance(915)
	host.sendJSON(map[string]any{"type": "stop-sharing", "shareGeneration": first})
	viewer.next("sharing-stopped")

	start(second, "sharing-started")
	nextPreparedRoute(t, viewer)
	clock.advance(200)
	host.sendJSON(map[string]any{"type": "abandon-room"})
	viewer.next("room-closed")

	roomID := h.room.RoomID
	assertMonitorEvents(t, events(), []monitor.Event{
		{Type: monitor.HostShareStarted, TSMS: 10_000, RoomID: roomID, ShareSeq: 1, RoutePolicy: "p2p-only"},
		{Type: monitor.ViewerAbandoned, TSMS: 10_915, RoomID: roomID, ShareSeq: 1, ViewerSeq: 1, DurationMS: 915},
		{Type: monitor.HostShareStopped, TSMS: 10_915, RoomID: roomID, ShareSeq: 1, DurationMS: 915},
		{Type: monitor.HostShareStarted, TSMS: 10_915, RoomID: roomID, ShareSeq: 2, RoutePolicy: "p2p-only"},
		{Type: monitor.ViewerAbandoned, TSMS: 11_115, RoomID: roomID, ShareSeq: 2, ViewerSeq: 1, DurationMS: 200},
		{Type: monitor.HostShareStopped, TSMS: 11_115, RoomID: roomID, ShareSeq: 2, DurationMS: 200},
	})
}

func TestMonitorFirstWatchOutcomes(t *testing.T) {
	for _, outcome := range []string{"exhausted", "empty", "decode then ready", "disconnect"} {
		t.Run(outcome, func(t *testing.T) {
			h, clock, events := monitorHarness(t, harnessOptions{endpointMediaCopyCapacity: 1})
			host := openClient(t, h)
			hostAuth := authenticate(t, host, h.room, protocol.RoleHost, "monitor-host", 1,
				testShareGeneration, presenceOptions{})
			// Fill the only Host slot without offering a Viewer relay.
			if outcome == "empty" {
				first := openClient(t, h)
				authenticate(t, first, h.room, protocol.RoleViewer, "monitor-first", 0, "", presenceOptions{})
				commitPreparedRoute(t, first)
			}
			viewer := openClient(t, h)
			viewerAuth := authenticate(t, viewer, h.room, protocol.RoleViewer, "monitor-viewer", 0, "", presenceOptions{})
			want := monitor.Event{TSMS: 10_411, RoomID: h.room.RoomID, ShareSeq: 1, ViewerSeq: 1,
				DurationMS: 411, AttemptedRoutes: "direct"}
			var prepared routeUpdate
			if outcome != "empty" {
				prepared = nextPreparedRoute(t, viewer)
				clock.advance(411)
			}
			var expected []monitor.Event
			switch outcome {
			case "exhausted", "empty":
				if outcome == "empty" {
					want.TSMS, want.DurationMS, want.ViewerSeq, want.AttemptedRoutes = 10_000, 0, 2, ""
				} else {
					failMonitorRoute(viewer, "prepare", prepared.Revision, prepared.Candidate.ConnectionID)
				}
				expectMatch(t, viewer.next("route-status").raw, `{"state":"failed","reason":"route-exhausted"}`)
				want.Type, want.Reason, want.RoutePolicy = monitor.ViewerWatchFailed, "route-exhausted", "p2p-only-opt"
				expected = []monitor.Event{want}
			case "decode then ready":
				for _, failure := range []protocol.VideoReceiveFailure{protocol.AV1Rejected, protocol.VideoRejected} {
					viewer.sendJSON(map[string]any{"type": "viewer-receive-failure",
						"shareGeneration": testShareGeneration, "failure": failure})
				}
				viewer.sendJSON(map[string]any{"type": "signaling-challenge", "sequence": 1})
				viewer.next("signaling-challenge-response")
				want.Type, want.Reason, want.RoutePolicy = monitor.ViewerWatchFailed, "AV1_REJECTED", "p2p-only-opt"
				expected = []monitor.Event{want}
				clock.advance(273)
				readyMonitorRoute(t, viewer, prepared)
				// Late playback must not add another first-view sample.
			case "disconnect":
				h.closeClient(viewer)
				clock.advance(100)
				if !waitFor(t, defaultWait, func() bool { return len(events()) == 2 }) {
					t.Fatal("the disconnected Viewer was not recorded as abandoned")
				}
				want.Type, want.AttemptedRoutes = monitor.ViewerAbandoned, ""
				expected = []monitor.Event{want}
			}
			recorded := events()
			if outcome == "empty" {
				recorded = recorded[1:]
			}
			assertMonitorEvents(t, recorded[1:], expected)
			var hostSessionID, viewerSessionID string
			h.locked(func() {
				host, _ := h.store.GetConnectedHost(h.room.RoomID)
				viewer, _ := h.store.GetConnectedViewer(h.room.RoomID, viewerAuth.PeerID)
				hostSessionID, viewerSessionID = host.SessionID, viewer.SessionID
			})
			encoded, err := json.Marshal(recorded)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{testShareGeneration, hostAuth.PeerID, viewerAuth.PeerID, hostSessionID, viewerSessionID, prepared.Candidate.ConnectionID} {
				if id != "" && strings.Contains(string(encoded), id) {
					t.Fatal("monitor emitted a raw identifier")
				}
			}
		})
	}
}

func TestMonitorQueuedWatch(t *testing.T) {
	for _, outcome := range []string{"ready", "left", "stop"} {
		t.Run(outcome, func(t *testing.T) {
			timers := &timerQueue{}
			h, clock, events := monitorHarness(t, harnessOptions{afterFunc: timers.afterFunc})
			host := openClient(t, h)
			authenticate(t, host, h.room, protocol.RoleHost, "queue-host", 2, testShareGeneration, presenceOptions{roomSession: true})
			first := openClient(t, h)
			authenticate(t, first, h.room, protocol.RoleViewer, "queue-first", 0, "", presenceOptions{})
			prepared := nextPreparedRoute(t, first)
			second := openClient(t, h)
			authenticate(t, second, h.room, protocol.RoleViewer, "queue-second", 0, "", presenceOptions{})
			clock.advance(4000)
			want, elapsed := monitor.ViewerAbandoned, int64(4000)
			switch outcome {
			case "ready":
				readyMonitorRoute(t, first, prepared)
				next := nextPreparedRoute(t, second)
				clock.advance(200)
				readyMonitorRoute(t, second, next)
				want, elapsed = monitor.ViewerWatchSucceeded, 4200
			case "left":
				h.closeClient(second)
				clock.advance(100)
				timers.fire(50 * time.Millisecond)
			case "stop":
				host.sendJSON(map[string]any{"type": "stop-sharing", "shareGeneration": testShareGeneration})
				second.next("sharing-stopped")
			}
			count := 0
			for _, e := range events() {
				if e.ViewerSeq == 2 {
					count++
					if e.Type != want || e.DurationMS != elapsed {
						t.Fatalf("queued watch = %+v", e)
					}
				}
			}
			if count != 1 {
				t.Fatalf("queued Viewer outcomes: %+v", events())
			}
		})
	}
}

func TestMonitorHostDisconnect(t *testing.T) {
	timers := &timerQueue{}
	h, clock, events := monitorHarness(t, harnessOptions{afterFunc: timers.afterFunc})
	join := func() *testClient {
		host := openClient(t, h)
		authenticate(t, host, h.room, protocol.RoleHost, "host-resume", 2, testShareGeneration, presenceOptions{roomSession: true})
		return host
	}
	host := join()
	clock.advance(100)
	h.closeClient(host)
	clock.advance(100)
	host = join()
	timers.fire(defaultViewerDisconnectGraceMs * time.Millisecond)
	if len(events()) != 1 {
		t.Fatalf("split reconnect: %+v", events())
	}
	viewer := openClient(t, h)
	authenticate(t, viewer, h.room, protocol.RoleViewer, "watch-resume", 0, "", presenceOptions{})
	nextPreparedRoute(t, viewer)
	clock.advance(200)
	h.closeClient(host)
	clock.advance(3600000)
	timers.fire(defaultViewerDisconnectGraceMs * time.Millisecond)
	assertMonitorEvents(t, events()[1:], []monitor.Event{
		{Type: monitor.ViewerAbandoned, RoomID: h.room.RoomID, TSMS: 10400, ShareSeq: 1, ViewerSeq: 1, DurationMS: 200},
		{Type: monitor.HostShareStopped, RoomID: h.room.RoomID, TSMS: 10400, ShareSeq: 1, DurationMS: 400},
	})
	join()
	if got := events(); len(got) < 4 || got[3].Type != monitor.HostShareStarted || got[3].ShareSeq != 2 {
		t.Fatalf("missing new observation: %+v", got)
	}
}

func TestMonitorRetainedPictureAfterHostGrace(t *testing.T) {
	timers := &timerQueue{}
	h, clock, events := monitorHarness(t, harnessOptions{afterFunc: timers.afterFunc})
	join := func() *testClient {
		host := openClient(t, h)
		authenticate(t, host, h.room, protocol.RoleHost, "retained-host", 2, testShareGeneration, presenceOptions{roomSession: true})
		return host
	}
	host := join()
	viewer := openClient(t, h)
	authenticate(t, viewer, h.room, protocol.RoleViewer, "retained-viewer", 0, "", presenceOptions{})
	readyMonitorRoute(t, viewer, nextPreparedRoute(t, viewer))
	h.closeClient(host)
	clock.advance(defaultViewerDisconnectGraceMs)
	timers.fire(defaultViewerDisconnectGraceMs * time.Millisecond)
	host = join()
	host.sendJSON(map[string]any{"type": "stop-sharing", "shareGeneration": testShareGeneration})
	viewer.next("sharing-stopped")
	got := events()
	if len(got) != 5 || got[1].Type != monitor.ViewerWatchSucceeded || got[4].Type != monitor.HostShareStopped {
		t.Fatalf("retained picture created a new watch outcome: %+v", got)
	}
}

func TestMonitorWatchRepair(t *testing.T) {
	for _, recoverWatch := range []bool{true, false} {
		name := "lost"
		if recoverWatch {
			name = "recovered"
		}
		t.Run(name, func(t *testing.T) {
			fallback := &SfuFallback{Media: sfutest.New(),
				Admission: sfu.NewAdmission(sfu.AdmissionOptions{IngressCapacity: 1, EgressCapacity: 2})}
			h, clock, events := monitorHarness(t, harnessOptions{sfu: fallback})
			host := openClient(t, h)
			authenticate(t, host, h.room, protocol.RoleHost, "repair-host", 1, testShareGeneration, presenceOptions{})
			viewer := openClient(t, h)
			auth := authenticate(t, viewer, h.room, protocol.RoleViewer, "repair-viewer", 0, "", presenceOptions{})
			first := nextPreparedRoute(t, viewer)
			clock.advance(120)
			readyMonitorRoute(t, viewer, first)
			var active activeViewerMediaEdge
			h.locked(func() { active, _ = h.server.router.resolveActiveViewerMediaEdge(h.room.RoomID, auth.PeerID) })
			clock.advance(80)
			failMonitorRoute(viewer, "active", active.revision, active.connectionID)
			recovery := nextPreparedRoute(t, viewer)
			if recovery.Candidate.Transport != "sfu" {
				t.Fatalf("recovery did not prepare SFU: %+v", recovery)
			}
			clock.advance(600)
			roomID := h.room.RoomID
			final := monitor.Event{TSMS: 10_800, RoomID: roomID, ShareSeq: 1, ViewerSeq: 1, DurationMS: 600}
			if recoverWatch {
				readyMonitorRoute(t, viewer, recovery)
				final.Type, final.RouteKind = monitor.ViewerWatchRecovered, "sfu"
			} else {
				failMonitorRoute(viewer, "prepare", recovery.Revision, recovery.Candidate.ConnectionID)
				expectMatch(t, viewer.next("route-status").raw, `{"state":"failed","reason":"route-exhausted"}`)
				final.Type, final.Reason, final.AttemptedRoutes, final.RoutePolicy = monitor.ViewerWatchLost, "route-exhausted", "sfu", "p2p-sfu-opt"
			}
			assertMonitorEvents(t, events()[1:], []monitor.Event{
				{Type: monitor.ViewerWatchSucceeded, TSMS: 10_120, RoomID: roomID, ShareSeq: 1, ViewerSeq: 1,
					DurationMS: 120, RouteKind: "direct", AttemptedRoutes: "direct", RoutePolicy: "p2p-sfu-opt"},
				{Type: monitor.ViewerWatchInterrupted, TSMS: 10_200, RoomID: roomID, ShareSeq: 1, ViewerSeq: 1, RouteKind: "direct"},
				final,
			})
		})
	}
}

func TestMonitorIgnoresBackgroundConvergence(t *testing.T) {
	h := newRouterHarness(t, routerHarnessOptions{capacity: 2})
	var events []monitor.Event
	s := &Server{now: h.router.now, router: h.router, shares: map[string]roomShare{},
		monitor: func(event monitor.Event) { events = append(events, event) }}
	h.router.hooks.videoObserver = func(roomID string, rm *roomRuntime) route.VideoObserver {
		s.shares[roomID] = roomShare{routePolicy: qualityPolicy}
		s.monitorShareStarted(roomID, "")
		return shareRouteObserver{server: s, roomID: roomID, runtime: rm}
	}
	h.router.hooks.videoRouteFailed = s.monitorRouteFailure
	created, _, first, _, _, prepared := prepareQualityConvergence(h, nil)
	h.locked(func() {
		before := slices.Clone(events)
		if len(before) != 3 || before[1].Type != monitor.ViewerWatchSucceeded || before[2].Type != monitor.ViewerWatchSucceeded {
			t.Fatalf("missing initial watch successes: %+v", before)
		}
		h.doReadyApproved(first, int64(prepared.Revision))
		if edge := h.doMustEdge(created.RoomID, first.peerID); edge.connectionID != prepared.Candidate.ConnectionID {
			t.Fatal("quality candidate did not commit")
		}
		assertMonitorEvents(t, events, before)
	})
}

func TestMonitorWatchFallbackAttemptOrder(t *testing.T) {
	for _, carrier := range []string{protocol.RelayServer, protocol.RelayAgoraEconomy, protocol.RelayAgoraRealtime} {
		t.Run(carrier, func(t *testing.T) {
			fallback := &SfuFallback{Media: sfutest.New(),
				Admission: sfu.NewAdmission(sfu.AdmissionOptions{IngressCapacity: 1, EgressCapacity: 2})}
			kind := "sfu"
			if carrier != protocol.RelayServer {
				relay, _ := signalTestAgora(t, sfutest.New(), 100, false, nil)
				fallback.Media, fallback.Agora = relay, relay
				kind = "agora"
			}
			h, clock, events := monitorHarness(t, harnessOptions{sfu: fallback})
			host := openClient(t, h)
			policy := protocol.RoutePolicy{Relay: carrier}
			authenticate(t, host, h.room, protocol.RoleHost, "fallback-host", 1,
				testShareGeneration, presenceOptions{routePolicy: &policy})
			viewer := openClient(t, h)
			authenticate(t, viewer, h.room, protocol.RoleViewer, "fallback-viewer", 0, "", presenceOptions{})
			direct := nextPreparedRoute(t, viewer)
			failMonitorRoute(viewer, "prepare", direct.Revision, direct.Candidate.ConnectionID)
			next := nextPreparedRoute(t, viewer)
			clock.advance(250)
			readyMonitorRoute(t, viewer, next)
			code := "p2p-sfu"
			if kind == "agora" {
				code = "p2p-" + carrier
			}
			assertMonitorEvents(t, events()[1:], []monitor.Event{{
				Type: monitor.ViewerWatchSucceeded, TSMS: 10_250, RoomID: h.room.RoomID, ShareSeq: 1, ViewerSeq: 1,
				RoutePolicy: code, RouteKind: kind, AttemptedRoutes: "direct," + kind, DurationMS: 250,
			}})
		})
	}
}
