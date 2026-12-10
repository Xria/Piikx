package mediaedge

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/app/lan"
	"github.com/TNTcraftHIM/Piik/internal/diagnostics"
	"github.com/livekit/livekit-server/pkg/sfu"
	"github.com/pion/rtp"
	"github.com/pion/turn/v5"
	"github.com/pion/webrtc/v4"
)

func testICESocket(t *testing.T, engine *Engine) *iceSocket {
	t.Helper()
	socket, err := engine.newICESocket(nil, systemSocket)
	if err != nil {
		t.Fatal(err)
	}
	return socket
}

func TestEngineMediaAddressFamilies(t *testing.T) {
	type scenario struct {
		name, bind, receiver string
		peerInterface        string
		ipv6                 bool
	}
	cases := []scenario{
		{name: "default-to-IPv4", receiver: "127.0.0.1:0"},
		{name: "explicit-IPv4", bind: "127.0.0.1:0", receiver: "127.0.0.1:0"},
		{name: "explicit-IPv6", bind: "[::1]:0", receiver: "[::1]:0", ipv6: true},
	}
	if addresses, err := lan.List(); err == nil {
		// Exercise real interface enumeration, candidate selection and SRTP.
		// Prefer an RFC 1918 address when a TUN device is also up.
		choice := addresses[0]
		for _, address := range addresses {
			if net.ParseIP(address.Address).IsPrivate() {
				choice = address
				break
			}
		}
		ip, err := lan.InterfaceIPv4(addresses, choice.Name)
		if err != nil {
			t.Fatal(err)
		}
		cases = append(cases, scenario{name: "selected-interface", peerInterface: choice.Name, receiver: net.JoinHostPort(ip, "0")})
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if test.ipv6 {
				probe, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
				if err != nil {
					t.Skipf("IPv6 loopback UDP is unavailable: %v", err)
				}
				_ = probe.Close()
			}
			engine, err := NewEngine(EngineOptions{BindAddress: test.bind, IncludeLoopback: true, PeerInterface: func() string { return test.peerInterface }})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = engine.Close() })
			source, err := engine.NewSource("vp8", 1, 1, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = source.Close() })
			edge, err := engine.NewEdge(source, EdgeOptions{ConnectionID: test.name})
			if err != nil {
				t.Fatal(err)
			}
			receiver := newReceiverWithAudio(t, false, test.receiver)
			t.Cleanup(func() { _ = receiver.Close() })
			packets := make(chan *rtp.Packet, 1)
			receiver.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
				if packet, _, readErr := track.ReadRTP(); readErr == nil {
					packets <- packet
				}
			})
			connectEdgeToReceiver(t, edge, receiver)
			pair, err := edge.sender.Transport().ICETransport().GetSelectedCandidatePair()
			if err != nil || pair == nil {
				t.Fatalf("selected ICE pair is unavailable: %v", err)
			}
			if (net.ParseIP(pair.Local.Address).To4() == nil) != test.ipv6 ||
				(net.ParseIP(pair.Remote.Address).To4() == nil) != test.ipv6 ||
				int(pair.Local.Port) != edge.socket.localPort {
				t.Fatal("ICE selected a different address family or media socket")
			}
			if test.peerInterface != "" {
				ip, _, err := net.SplitHostPort(test.receiver)
				if err != nil || pair.Local.Address != ip {
					t.Fatalf("selected ICE pair did not use the requested interface: %v", err)
				}
			}
			allowedPorts := map[int]struct{}{edge.socket.localPort: {}}
			if edge.socket.localPort6 != 0 {
				allowedPorts[edge.socket.localPort6] = struct{}{}
			}
			sawIPv6Candidate := false
			for _, stats := range edge.connection.GetStats() {
				if candidate, ok := stats.(webrtc.ICECandidateStats); ok && candidate.Type == webrtc.StatsTypeLocalCandidate {
					if _, allowed := allowedPorts[int(candidate.Port)]; !allowed {
						t.Fatal("ICE candidate did not use the shared media port")
					}
					if net.ParseIP(candidate.IP).To4() == nil {
						sawIPv6Candidate = true
					}
				}
			}
			if edge.socket.mux6 != nil && !sawIPv6Candidate {
				t.Fatal("the selected interface's IPv6 mux did not gather a host candidate")
			}
			if err = writeSourceFrame(source, sfu.VP8KeyFrame8x8, time.Second, time.Second/30); err != nil {
				t.Fatal(err)
			}
			if packet := waitPacket(t, packets); len(packet.Payload) == 0 || !packet.Marker {
				t.Fatal("direct ICE/DTLS transport did not deliver the video frame")
			}
			if err = engine.Close(); err != nil {
				t.Fatal(err)
			}
			if edge.State() != webrtc.PeerConnectionStateClosed {
				t.Fatal("engine shutdown retained its media edge")
			}
			address, err := net.ResolveUDPAddr("udp", edge.socket.mux.LocalAddr().String())
			if err != nil {
				t.Fatal(err)
			}
			reopened, err := net.ListenUDP("udp", address)
			if err != nil {
				t.Fatal("engine shutdown retained its UDP listener")
			}
			_ = reopened.Close()
			if edge.socket.mux6 != nil {
				address6, err := net.ResolveUDPAddr("udp", edge.socket.mux6.LocalAddr().String())
				if err != nil {
					t.Fatal(err)
				}
				reopened6, err := net.ListenUDP("udp6", address6)
				if err != nil {
					t.Fatal("engine shutdown retained its IPv6 UDP listener")
				}
				_ = reopened6.Close()
			}
		})
	}
}

func TestOfflinePeerInterfaceDoesNotAffectPublication(t *testing.T) {
	name := "piik-test-unavailable-interface"
	engine, err := NewEngine(EngineOptions{PeerInterface: func() string { return name }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	if _, err := engine.newICESocket(nil, peerSocket); err == nil {
		t.Fatal("offline peer interface fell back to another route")
	}
	if _, err := engine.BeginPunch("offline", nil, nil, strings.Repeat("ab", 32)); err == nil {
		t.Fatal("offline punch fell back to another route")
	}
	source, err := engine.NewSource("vp8", 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	publication, err := engine.NewPublication(source, EdgeOptions{ConnectionID: "sfu"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = publication.Close() })
	if address := publication.signaling.socket.mux.LocalAddr().(*net.UDPAddr); !address.IP.IsUnspecified() {
		t.Fatalf("publication did not bind to the system address: %v", address)
	}
	name = ""
	peer, err := engine.newICESocket(nil, peerSocket)
	if err != nil || !peer.mux.LocalAddr().(*net.UDPAddr).IP.IsUnspecified() {
		t.Fatalf("restoring system routing: %v", err)
	}
	if peer.mux6 != nil {
		t.Fatal("the unselected system route opened a second media mux")
	}
}

func TestICESocketSTUNUsesOnePortForBothFamilies(t *testing.T) {
	engine, err := NewEngine(EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	socket := testICESocket(t, engine)
	for _, test := range []struct {
		network string
		ip      net.IP
	}{
		{network: "udp4", ip: net.IPv4(127, 0, 0, 1)},
		{network: "udp6", ip: net.IPv6loopback},
	} {
		t.Run(test.network, func(t *testing.T) {
			bound, err := net.ResolveUDPAddr("udp", socket.mux.LocalAddr().String())
			if err != nil {
				t.Fatal(err)
			}
			if test.network == "udp6" && bound.IP.To4() != nil {
				t.Skip("Go selected the supported IPv4-only wildcard socket")
			}
			listener, err := net.ListenUDP(test.network, &net.UDPAddr{IP: test.ip})
			if err != nil {
				if test.network == "udp6" {
					t.Skipf("IPv6 loopback UDP is unavailable: %v", err)
				}
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			server, err := turn.NewServer(turn.ServerConfig{
				PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: listener}},
				LoggerFactory:     diagnostics.PionLoggerFactory(),
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = server.Close() })
			mapped, err := socket.querySTUN(t.Context(), socket.mux, listener.LocalAddr().(*net.UDPAddr))
			if err != nil {
				t.Fatal(err)
			}
			if mapped.Port != socket.localPort || !mapped.IP.Equal(test.ip) {
				t.Fatal("STUN observed a different socket or address family")
			}
			surveyURL := "stun:" + listener.LocalAddr().String()
			observed := make([]mappedAddress, 0, 1)
			socket.surveySTUN(t.Context(), []webrtc.ICEServer{{URLs: []string{surveyURL}}},
				func(mapped mappedAddress) { observed = append(observed, mapped) })
			if test.network == "udp4" {
				if len(observed) != 1 || observed[0].family != ipFamilyV4 ||
					observed[0].localPort != socket.localPort ||
					net.ParseIP(observed[0].address).To4() == nil {
					t.Fatalf("Native IPv4 survey did not retain its IPv4 media socket: %+v", observed)
				}
			} else {
				if len(observed) != 1 || observed[0].family != ipFamilyV6 ||
					observed[0].localPort != socket.localPort ||
					net.ParseIP(observed[0].address).To4() != nil {
					t.Fatalf("Native IPv6 survey did not retain its IPv6 media socket: %+v", observed)
				}
			}
		})
	}
}
