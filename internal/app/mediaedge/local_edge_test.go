package mediaedge

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/app/lan"
	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

func TestLocalBindAddresses(t *testing.T) {
	const loopback = "127.0.0.1:0"
	wifi := lan.Address{Name: "wifi", Address: "192.168.31.199"}
	tun := lan.Address{Name: "clash", Address: "198.18.0.1"}
	mixed := []lan.Address{wifi, tun, {Address: "169.254.1.2"}, {Address: "100.64.0.1"}}
	private := []lan.Address{{Name: "ethernet", Address: "10.0.0.2"}, wifi}
	wantPrivate := []string{loopback, "10.0.0.2:0", "192.168.31.199:0"}

	for _, tc := range []struct {
		name, bind, peer string
		addresses        []lan.Address
		listErr          error
		want             []string
	}{
		{name: "explicit IPv4 loopback", bind: loopback, addresses: mixed, want: []string{loopback}},
		{name: "explicit IPv6 loopback", bind: "[::1]:0", addresses: mixed, want: []string{"[::1]:0"}},
		{name: "private among virtual and special addresses", bind: ":0", addresses: mixed, want: []string{loopback, "192.168.31.199:0"}},
		{name: "private address order", bind: ":0", addresses: private, want: wantPrivate},
		{name: "selected interface first", bind: ":0", peer: wifi.Name, addresses: private, want: []string{loopback, "192.168.31.199:0", "10.0.0.2:0"}},
		{name: "offline selected interface", bind: ":0", peer: "offline", addresses: private, want: wantPrivate},
		{name: "selected TUN rejected", bind: ":0", peer: tun.Name, addresses: mixed, want: []string{loopback, "192.168.31.199:0"}},
		{name: "public fallback", bind: ":0", addresses: []lan.Address{{Address: "203.0.113.10"}, tun}, want: []string{loopback, "203.0.113.10:0"}},
		{name: "offline", bind: ":0", listErr: errors.New("offline"), want: []string{loopback}},
		{name: "TUN only", bind: ":0", addresses: []lan.Address{tun}, want: []string{loopback}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var peerInterface func() string
			if tc.peer != "" {
				peerInterface = func() string { return tc.peer }
			}
			got := localBindAddresses(tc.bind, peerInterface, func() ([]lan.Address, error) {
				return tc.addresses, tc.listErr
			})
			if !slices.Equal(got, tc.want) {
				t.Fatalf("localBindAddresses() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLocalEdgeBindsConcreteIPv4Sockets(t *testing.T) {
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	engine, err := NewEngine(EngineOptions{
		IncludeLoopback: true,
		PeerInterface:   func() string { return "piik-test-unavailable-interface" },
	})
	check(t, err)
	t.Cleanup(func() { _ = engine.Close() })
	source, err := engine.NewSource("vp8", 1, 1, nil)
	check(t, err)
	t.Cleanup(func() { _ = source.Close() })

	const tunIP = "198.18.0.1"
	connect := func(t *testing.T, receiver *webrtc.PeerConnection, offerID, extraCandidate string) (*Edge, net.IP) {
		t.Helper()
		t.Cleanup(func() { _ = receiver.Close() })
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		edge, err := engine.NewEdge(source, EdgeOptions{ConnectionID: offerID, Local: true})
		check(t, err)
		bound := make(map[string]*net.UDPAddr)
		t.Cleanup(func() {
			if err := edge.Close(); err != nil {
				t.Errorf("close local edge: %v", err)
			}
			for _, addr := range bound {
				reopened, err := net.ListenUDP("udp4", addr)
				if err != nil {
					t.Errorf("rebind %s after closing local edge: %v", addr, err)
					continue
				}
				_ = reopened.Close()
			}
		})
		benchmark := netip.MustParsePrefix("198.18.0.0/15")
		var lanIP net.IP
		var hasLoopback bool
		for _, addr := range edge.socket.listenAddresses() {
			udp, ok := addr.(*net.UDPAddr)
			if !ok {
				t.Fatalf("local edge listener %v is not a UDP address", addr)
			}
			ip := udp.AddrPort().Addr().Unmap()
			if !ip.Is4() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || benchmark.Contains(ip) {
				t.Fatalf("local edge listener %s is not a usable concrete IPv4 address", udp)
			}
			bound[udp.String()] = udp
			hasLoopback = hasLoopback || ip.String() == "127.0.0.1"
			if lanIP == nil && !ip.IsLoopback() {
				lanIP = udp.IP
			}
		}
		if !hasLoopback {
			t.Fatalf("local edge listeners %v are missing 127.0.0.1", bound)
		}

		offer, err := edge.CreateLocalOffer(ctx, offerID, false)
		check(t, err)
		foundCandidate := false
		for line := range strings.SplitSeq(offer.SDP, "\n") {
			value, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "a=candidate:")
			if !ok {
				continue
			}
			foundCandidate = true
			candidate, err := ice.UnmarshalCandidate(value)
			if err != nil {
				t.Fatalf("invalid ICE candidate %q: %v", value, err)
			}
			tuple := net.JoinHostPort(candidate.Address(), strconv.Itoa(candidate.Port()))
			if _, ok := bound[tuple]; !ok {
				t.Fatalf("ICE candidate %s does not match any bound listener %v", tuple, bound)
			}
		}
		if !foundCandidate {
			t.Fatal("local offer has no ICE candidates")
		}

		check(t, receiver.SetRemoteDescription(offer))
		gathered := webrtc.GatheringCompletePromise(receiver)
		_, err = (&Receiver{connection: receiver}).createAnswer()
		check(t, err)
		waitSignal(t, gathered, "answer ICE gathering")
		answer := *receiver.LocalDescription()
		if extraCandidate != "" {
			first := strings.Index(answer.SDP, "a=candidate:")
			if first < 0 {
				t.Fatal("receiver answer has no ICE candidates")
			}
			answer.SDP = answer.SDP[:first] + extraCandidate + "\r\n" + answer.SDP[first:]
		}
		check(t, edge.SetAnswer(answer, offerID))
		for edge.State() != webrtc.PeerConnectionStateConnected {
			if ctx.Err() != nil {
				t.Fatalf("edge state = %s: %v", edge.State(), ctx.Err())
			}
			time.Sleep(10 * time.Millisecond)
		}
		return edge, lanIP
	}

	var lanIP net.IP
	t.Run("loopback", func(t *testing.T) {
		_, lanIP = connect(t, newReceiver(t), "local_loopback_1", "")
	})
	t.Run("LAN", func(t *testing.T) {
		if lanIP == nil {
			t.Skip("no non-loopback IPv4 listener on this host")
		}
		udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: lanIP})
		check(t, err)
		mux := webrtc.NewICEUDPMux(nil, udp)
		t.Cleanup(func() { _ = mux.Close() })
		settings := webrtc.SettingEngine{}
		settings.SetICEUDPMux(mux)
		settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
		settings.SetIncludeLoopbackCandidate(false)
		// Keep loopback and other local interfaces out of the LAN receiver's ICE pairs.
		settings.SetRemoteIPFilter(func(ip net.IP) bool { return ip.Equal(lanIP) })
		receiver, err := webrtc.NewAPI(
			webrtc.WithMediaEngine(engine.media),
			webrtc.WithInterceptorRegistry(engine.interceptors),
			webrtc.WithSettingEngine(settings),
		).NewPeerConnection(webrtc.Configuration{})
		check(t, err)
		const tunCandidate = "a=candidate:clash 1 udp 2147483647 " + tunIP + " 9 typ host"
		edge, _ := connect(t, receiver, "local_lan_1", tunCandidate)
		pair, err := edge.sender.Transport().ICETransport().GetSelectedCandidatePair()
		check(t, err)
		if pair == nil || pair.Local.Address != lanIP.String() || pair.Remote.Address != lanIP.String() {
			t.Fatalf("selected ICE pair = %v, want %s on both sides", pair, lanIP)
		}
		for _, stat := range edge.connection.GetStats() {
			if candidate, ok := stat.(webrtc.ICECandidateStats); ok && candidate.Type == webrtc.StatsTypeRemoteCandidate && candidate.IP == tunIP {
				t.Fatalf("local edge accepted the synthetic TUN candidate: %+v", candidate)
			}
		}
	})
}

func TestLocalRestartRetainsMediaAndRejectsStaleAnswers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	engine, err := NewEngine(EngineOptions{BindAddress: "127.0.0.1:0", IncludeLoopback: true})
	check(err)
	t.Cleanup(func() { _ = engine.Close() })
	source, err := engine.NewSource("vp8", 1, 1, nil)
	check(err)
	t.Cleanup(func() { _ = source.Close() })
	edge, err := engine.NewEdge(source, EdgeOptions{ConnectionID: "local-preview", Local: true})
	check(err)
	t.Cleanup(func() { _ = edge.Close() })
	listeners := edge.socket.listenAddresses()
	if len(listeners) != 1 {
		t.Fatalf("explicit loopback bind opened %v, want one listener", listeners)
	}
	if addr, ok := listeners[0].(*net.UDPAddr); !ok || !addr.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("explicit loopback bind opened %v, want 127.0.0.1", listeners[0])
	}
	receiver := newReceiver(t)
	t.Cleanup(func() { _ = receiver.Close() })
	connection, transport, sender := edge.connection, edge.transport, edge.sender
	answer := func(offer webrtc.SessionDescription) webrtc.SessionDescription {
		t.Helper()
		check(receiver.SetRemoteDescription(offer))
		description, err := receiver.CreateAnswer(nil)
		check(err)
		gathered := webrtc.GatheringCompletePromise(receiver)
		check(receiver.SetLocalDescription(description))
		select {
		case <-gathered:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return *receiver.LocalDescription()
	}
	ufrag := func(sdp string) string {
		for _, line := range strings.Split(sdp, "\r\n") {
			if strings.HasPrefix(line, "a=ice-ufrag:") {
				return line
			}
		}
		t.Fatal("missing ICE credentials")
		return ""
	}
	initial, err := edge.CreateLocalOffer(ctx, "local_offer_1", false)
	check(err)
	if !strings.Contains(initial.SDP, "a=candidate:") || edge.localCandidates != nil {
		t.Fatal("local bridge did not use complete SDP")
	}
	oldAnswer := answer(initial)
	check(edge.SetAnswer(oldAnswer, "local_offer_1"))
	check(edge.SetAnswer(oldAnswer, "local_offer_1")) // Same transaction is idempotent.
	for _, offerID := range []string{"local_offer_2", "local_offer_3"} {
		offer, err := edge.CreateLocalOffer(ctx, offerID, true)
		check(err)
		if ufrag(initial.SDP) == ufrag(offer.SDP) {
			t.Fatal("restart reused ICE credentials")
		}
		if err = edge.SetAnswer(oldAnswer, "local_offer_1"); err == nil {
			t.Fatal("stale answer was accepted into a newer negotiation")
		}
		if _, err = edge.CreateLocalOffer(ctx, "overlapping_offer", true); err == nil {
			t.Fatal("an unanswered negotiation was replaced")
		}
		check(edge.SetAnswer(answer(offer), offerID))
		if edge.connection != connection || edge.transport != transport || edge.sender != sender || edge.source != source {
			t.Fatal("ICE recovery replaced a media owner")
		}
		initial = offer
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, err = edge.CreateLocalOffer(canceled, "canceled_offer", true); err == nil {
		t.Fatal("canceled operation changed negotiation")
	}
	if edge.localOfferID != "local_offer_3" {
		t.Fatal("canceled operation replaced offer identity")
	}
	check(edge.Close())
	if _, err = edge.CreateLocalOffer(ctx, "retired_offer", true); err == nil {
		t.Fatal("restart reopened a retired edge")
	}
}
