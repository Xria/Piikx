package stun

import (
	"bytes"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/pion/stun/v4"
)

func TestThreeSTUNListenersWithoutRelayAndWithCompleteShutdown(t *testing.T) {
	server, err := Listen(t.Context(), []string{"127.0.0.1:0", "127.0.0.1:0", "127.0.0.1:0"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	client, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for _, address := range server.Addresses {
		response := exchange(t, client, address, stun.BindingRequest)
		var mapped stun.XORMappedAddress
		if response.Type != stun.BindingSuccess || mapped.GetFrom(response) != nil {
			t.Fatal("STUN did not return a binding response")
		}
		local := client.LocalAddr().(*net.UDPAddr)
		if mapped.Port != local.Port || !mapped.IP.Equal(local.IP) {
			t.Fatal("STUN returned a different socket's address")
		}
		response = exchange(t, client, address, stun.NewType(stun.MethodAllocate, stun.ClassRequest))
		if response.Type.Class != stun.ClassErrorResponse || server.AllocationCount() != 0 {
			t.Fatal("STUN-only listener allowed TURN allocation")
		}
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	for _, address := range server.Addresses {
		reopened, err := net.ListenPacket("udp4", address.String())
		if err != nil {
			t.Fatal("STUN socket remained open after shutdown")
		}
		_ = reopened.Close()
	}
}

func TestOccupiedListenerRollsBackOnlyNewSockets(t *testing.T) {
	first, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	firstAddress := first.LocalAddr().String()
	_ = first.Close()
	occupied, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	server, err := Listen(t.Context(), []string{firstAddress, occupied.LocalAddr().String(), "127.0.0.1:0"}, nil)
	if err == nil || server != nil {
		if server != nil {
			_ = server.Close()
		}
		t.Fatal("occupied listener was accepted")
	}
	reopened, err := net.ListenPacket("udp4", firstAddress)
	if err != nil {
		t.Fatal("failed startup retained an earlier socket")
	}
	_ = reopened.Close()
	if err := occupied.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal("failed startup closed a foreign socket")
	}
}

func TestIPv4AndIPv6ListenersServeAndClose(t *testing.T) {
	probe, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback is unavailable: %v", err)
	}
	_ = probe.Close()
	server, err := Listen(t.Context(), []string{"127.0.0.1:0"}, []string{"[::1]:0"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	if len(server.Addresses) != 2 {
		t.Fatalf("bound listeners = %v, want one per family", server.Addresses)
	}
	ipv4, ipv6 := server.Addresses[0], server.Addresses[1]
	if ipv4.(*net.UDPAddr).IP.To4() == nil || ipv6.(*net.UDPAddr).IP.To4() != nil {
		t.Fatalf("listener families = %v", server.Addresses)
	}
	exchanges := []struct {
		network, local string
		address        net.Addr
	}{
		{"udp4", "127.0.0.1:0", ipv4},
		{"udp6", "[::1]:0", ipv6},
	}
	clients := make([]net.PacketConn, 0, len(exchanges))
	defer func() {
		for _, client := range clients {
			_ = client.Close()
		}
	}()
	for _, exchangeTarget := range exchanges {
		client, err := net.ListenPacket(exchangeTarget.network, exchangeTarget.local)
		if err != nil {
			t.Fatal(err)
		}
		clients = append(clients, client)
		response := exchange(t, client, exchangeTarget.address, stun.BindingRequest)
		var mapped stun.XORMappedAddress
		if response.Type != stun.BindingSuccess || mapped.GetFrom(response) != nil {
			t.Fatalf("%s STUN did not return a binding response", exchangeTarget.network)
		}
		local := client.LocalAddr().(*net.UDPAddr)
		if mapped.Port != local.Port || !mapped.IP.Equal(local.IP) {
			t.Fatalf("%s STUN returned a different socket's address", exchangeTarget.network)
		}
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	for index, address := range server.Addresses {
		reopened, err := net.ListenPacket(exchanges[index].network, address.String())
		if err != nil {
			t.Fatalf("%s socket remained open after shutdown", exchanges[index].network)
		}
		_ = reopened.Close()
	}
}

func TestListenerShapeIsValidatedBeforeBinding(t *testing.T) {
	cases := []struct {
		name       string
		addresses4 []string
		addresses6 []string
		want       string
	}{
		{"no listener", nil, nil, "one or three IPv4 UDP listeners"},
		{"two IPv4 listeners", []string{"127.0.0.1:0", "127.0.0.1:0"}, nil,
			"one or three IPv4 UDP listeners"},
		{"two IPv6 listeners", []string{"127.0.0.1:0"}, []string{"[::1]:0", "[::1]:0"},
			"at most one IPv6 UDP listener"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server, err := Listen(t.Context(), testCase.addresses4, testCase.addresses6)
			if server != nil {
				_ = server.Close()
			}
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("Listen error = %v, want %q", err, testCase.want)
			}
		})
	}
}

func TestOccupiedIPv6ListenerRollsBackIPv4Sockets(t *testing.T) {
	occupied, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback is unavailable: %v", err)
	}
	defer occupied.Close()
	first, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	firstAddress := first.LocalAddr().String()
	_ = first.Close()
	server, err := Listen(t.Context(), []string{firstAddress}, []string{occupied.LocalAddr().String()})
	if server != nil {
		_ = server.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "udp6") ||
		!strings.Contains(err.Error(), occupied.LocalAddr().String()) {
		t.Fatalf("Listen error = %v, want udp6 and its address", err)
	}
	reopened, err := net.ListenPacket("udp4", firstAddress)
	if err != nil {
		t.Fatal("failed startup retained an IPv4 socket")
	}
	_ = reopened.Close()
}

func exchange(t *testing.T, client net.PacketConn, destination net.Addr, kind stun.MessageType) *stun.Message {
	t.Helper()
	request := stun.MustBuild(stun.TransactionID, kind)
	if err := client.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.WriteTo(request.Raw, destination); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 1500)
	count, source, err := client.ReadFrom(buffer)
	if err != nil {
		t.Fatal(err)
	}
	response := &stun.Message{Raw: buffer[:count]}
	if response.Decode() != nil || source.String() != destination.String() ||
		!bytes.Equal(response.TransactionID[:], request.TransactionID[:]) {
		t.Fatal("STUN response identity did not match")
	}
	return response
}
