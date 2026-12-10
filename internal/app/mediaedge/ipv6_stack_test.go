package mediaedge

import (
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/app/lan"
	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

// dualStackInterface names a real interface carrying both families. The host
// determines the cases; every test skips when it cannot create the condition.
func dualStackInterface(t *testing.T) string {
	t.Helper()
	ipv4, err := lan.List()
	if err != nil || len(ipv4) == 0 {
		t.Skipf("LAN IPv4 enumeration is unavailable: %v", err)
	}
	ipv6, err := lan.ListIPv6()
	if err != nil || len(ipv6) == 0 {
		t.Skipf("the host has no usable IPv6 address: %v", err)
	}
	hasIPv6 := make(map[string]bool, len(ipv6))
	for _, address := range ipv6 {
		hasIPv6[address.Name] = true
	}
	name := ""
	for _, address := range ipv4 {
		if hasIPv6[address.Name] && (name == "" || address.Name < name) {
			name = address.Name
		}
	}
	if name == "" {
		t.Skip("no active interface carries both IPv4 and IPv6")
	}
	return name
}

// A selected interface binds one IPv6 address beside the primary IPv4 mux.
func TestPeerSocketAddsSelectedInterfaceIPv6Mux(t *testing.T) {
	name := dualStackInterface(t)
	engine, err := NewEngine(EngineOptions{PeerInterface: func() string { return name }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	socket, err := engine.newICESocket(nil, peerSocket)
	if err != nil {
		t.Fatal(err)
	}
	if socket.mux6 == nil || socket.localPort6 < 1 || socket.localPort6 == socket.localPort {
		t.Fatalf("selected interface IPv6 mux = %v, ports %d/%d",
			socket.mux6 != nil, socket.localPort, socket.localPort6)
	}
	families := map[bool]bool{}
	for _, address := range socket.listenAddresses() {
		udp, ok := address.(*net.UDPAddr)
		if !ok {
			t.Fatalf("listen address = %T", address)
		}
		families[udp.IP.To4() == nil] = true
	}
	if !families[true] || !families[false] {
		t.Fatalf("listen families = %v, want one address per family", families)
	}
	// Pion must gather the IPv6 host candidate from the additive mux.
	connection, err := socket.newPeerConnection()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = connection.CreateDataChannel("ipv6", nil); err != nil {
		t.Fatal(err)
	}
	gathered := make(chan *webrtc.ICECandidate, 8)
	connection.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate != nil {
			gathered <- candidate
		}
	})
	offer, err := connection.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = connection.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	found := false
	for !found {
		select {
		case candidate := <-gathered:
			candidateText := candidate.ToJSON().Candidate
			fields := strings.Fields(candidateText)
			if len(fields) > 3 && fields[2] == "udp" && strings.Contains(candidateText, " typ host ") {
				ip := net.ParseIP(fields[4])
				found = ip != nil && ip.To4() == nil && fields[5] == strconv.Itoa(socket.localPort6)
			}
		case <-deadline:
			t.Fatal("the selected interface's IPv6 mux did not gather a host candidate")
		}
	}
	_ = connection.Close()
	address4, err := net.ResolveUDPAddr("udp", socket.mux.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	address6, err := net.ResolveUDPAddr("udp", socket.mux6.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err = engine.Close(); err != nil {
		t.Fatal(err)
	}
	reopened4, err := net.ListenUDP("udp", address4)
	if err != nil {
		t.Fatal("engine shutdown retained its IPv4 media socket")
	}
	_ = reopened4.Close()
	reopened6, err := net.ListenUDP("udp6", address6)
	if err != nil {
		t.Fatal("engine shutdown retained its IPv6 media socket")
	}
	_ = reopened6.Close()
}

// An interface without IPv6 keeps its single IPv4 mux.
func TestPeerSocketWithoutIPv6KeepsPrimaryMux(t *testing.T) {
	ipv4, err := lan.List()
	if err != nil || len(ipv4) == 0 {
		t.Skipf("LAN IPv4 enumeration is unavailable: %v", err)
	}
	original := listIPv6Addresses
	t.Cleanup(func() { listIPv6Addresses = original })
	listIPv6Addresses = func() ([]lan.Address, error) { return nil, nil }
	engine, err := NewEngine(EngineOptions{PeerInterface: func() string { return ipv4[0].Name }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	socket, err := engine.newICESocket(nil, peerSocket)
	if err != nil {
		t.Fatal(err)
	}
	if socket.mux6 != nil || socket.localPort6 != 0 {
		t.Fatal("an interface without IPv6 opened a second media mux")
	}
}

// The survey picks a socket only for families that socket can actually carry.
func TestSurveySocketFamilySelection(t *testing.T) {
	cases := []struct {
		name        string
		network     string
		address     string
		withIPv6Mux bool
		wantIPv4    bool
		wantIPv6    bool
	}{
		{name: "specified IPv4 wildcard", network: "udp4", address: "0.0.0.0:0", wantIPv4: true},
		{name: "specified IPv6 wildcard", network: "udp6", address: "[::]:0", wantIPv4: true, wantIPv6: true},
		{name: "explicit IPv6 loopback", network: "udp6", address: "[::1]:0", wantIPv6: true},
		{name: "dual mux", network: "udp4", address: "127.0.0.1:0", withIPv6Mux: true, wantIPv4: true, wantIPv6: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			mux, port, err := listenUDPMux(testCase.network, testCase.address)
			if err != nil {
				if testCase.network == "udp6" {
					t.Skipf("IPv6 loopback UDP is unavailable: %v", err)
				}
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mux.Close() })
			var mux6 *ice.UDPMuxDefault
			port6 := 0
			if testCase.withIPv6Mux {
				mux6, port6, err = listenUDPMux("udp6", "[::1]:0")
				if err != nil {
					t.Skipf("IPv6 loopback UDP is unavailable: %v", err)
				}
				t.Cleanup(func() { _ = mux6.Close() })
			}
			socket := &iceSocket{mux: mux, mux6: mux6, localPort: port, localPort6: port6}
			if _, familyPort, available := socket.surveySocket(ipFamilyV4); available != testCase.wantIPv4 ||
				(available && familyPort != port) {
				t.Fatalf("IPv4 survey socket = %v/%d, want available=%v port=%d", available, familyPort, testCase.wantIPv4, port)
			}
			selected, familyPort, available := socket.surveySocket(ipFamilyV6)
			if available != testCase.wantIPv6 || (available && familyPort != port6 && testCase.withIPv6Mux) {
				t.Fatalf("IPv6 survey socket = %v/%d, want available=%v port=%d", available, familyPort, testCase.wantIPv6, port6)
			}
			if testCase.withIPv6Mux && available && selected != mux6 {
				t.Fatal("IPv6 survey did not select the additive mux")
			}
		})
	}
}

// The unselected system route reuses its dual-stack wildcard socket, so Pion's
// mux expansion must still publish IPv6 host candidates for Android/Windows.
func TestUnselectedRouteGathersIPv6HostCandidate(t *testing.T) {
	if addresses, err := lan.ListIPv6(); err != nil || len(addresses) == 0 {
		t.Skip("the host has no usable IPv6 address")
	}
	engine, err := NewEngine(EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	socket, err := engine.newICESocket(nil, peerSocket)
	if err != nil {
		t.Fatal(err)
	}
	if socket.mux6 != nil {
		t.Fatal("the unselected system route opened a second media mux")
	}
	connection, err := socket.newPeerConnection()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = connection.CreateDataChannel("ipv6", nil); err != nil {
		t.Fatal(err)
	}
	gathered := make(chan *webrtc.ICECandidate, 16)
	connection.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate != nil {
			gathered <- candidate
		}
	})
	offer, err := connection.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = connection.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case candidate := <-gathered:
			candidateText := candidate.ToJSON().Candidate
			fields := strings.Fields(candidateText)
			if len(fields) > 5 && fields[2] == "udp" &&
				strings.Contains(candidateText, " typ host ") &&
				net.ParseIP(fields[4]) != nil && net.ParseIP(fields[4]).To4() == nil &&
				fields[5] == strconv.Itoa(socket.localPort) {
				return
			}
		case <-deadline:
			t.Fatal("the unselected dual-stack route did not gather an IPv6 host candidate")
		}
	}
}

// Survey candidates publish the observing port per family; gateway mappings
// stay IPv4 because PCP/NAT-PMP only prepares an IPv4 path.
func TestSurveyCandidatePublishesFamilyPortAndGatewayStaysIPv4(t *testing.T) {
	socket := &iceSocket{ctx: t.Context(), localPort: 50_000, localPort6: 60_000}
	var emitted []*webrtc.ICECandidateInit
	gathering := newLocalCandidateGathering(socket, nil, nil, "fragment",
		func(candidate *webrtc.ICECandidateInit) { emitted = append(emitted, candidate) })
	t.Cleanup(gathering.close)
	gathering.emitSurveyCandidate(mappedAddress{address: "203.0.113.7", port: 41_000,
		serverIndex: 1, family: ipFamilyV4, localPort: 50_000})
	gathering.emitSurveyCandidate(mappedAddress{address: "2001:db8::1", port: 42_000,
		serverIndex: 2, family: ipFamilyV6, localPort: 60_000})
	gathering.mappedPort = 50_500
	gathering.emitMappedCandidate(mappedAddress{address: "2001:db8::2", port: 42_001,
		serverIndex: 2, family: ipFamilyV6, localPort: 60_000})
	if len(emitted) != 2 {
		t.Fatalf("emitted %d candidates, want two survey candidates and no IPv6 gateway candidate", len(emitted))
	}
	want := []string{
		"candidate:ns1 1 udp " + strconv.Itoa(surveyCandidatePriority) +
			" 203.0.113.7 41000 typ srflx raddr 0.0.0.0 rport 50000",
		"candidate:ns2 1 udp " + strconv.Itoa(surveyCandidatePriority) +
			" 2001:db8::1 42000 typ srflx raddr :: rport 60000",
	}
	for index, candidate := range emitted {
		if candidate.Candidate != want[index] {
			t.Fatalf("candidate %d = %q, want %q", index, candidate.Candidate, want[index])
		}
		if candidate.UsernameFragment == nil || *candidate.UsernameFragment != "fragment" {
			t.Fatal("survey candidate lost its gathering generation")
		}
	}
	gathering.emitMappedCandidate(mappedAddress{address: "203.0.113.7", port: 41_000,
		serverIndex: 1, family: ipFamilyV4, localPort: 50_000})
	if len(emitted) != 3 || !strings.Contains(emitted[2].Candidate, "candidate:mp1 ") ||
		!strings.HasSuffix(emitted[2].Candidate, "rport 50000") {
		t.Fatalf("IPv4 gateway candidate = %+v", emitted)
	}
}
