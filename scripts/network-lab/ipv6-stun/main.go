// IPv6 STUN lab probe: reports whether this host obtains IPv6 server-reflexive
// mappings, whether the mapped port matches the socket's local port, and whether
// one socket keeps one mapping across destinations (endpoint-independent
// mapping). It prints every non-loopback, non-link-local IPv6 address and
// queries the listed STUN servers over IPv6 only; it opens no listeners other
// than the probes' own sockets and changes no configuration.
//
// Usage:
//
//	go run ./scripts/network-lab/ipv6-stun
//	go run ./scripts/network-lab/ipv6-stun 240e:xxxx::1:3478 stun.l.google.com:19302
//
// Expected on a working NAT6 or native-IPv6 host: a mapped global address per
// local address, portPreserved=true, and line "== same socket" reporting one
// identical mapped address:port for both destinations. A timeout means the host
// cannot use that STUN server over IPv6; per-address failures are expected for
// VPN or tunnel interfaces.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/pion/stun/v4"
)

// Default destinations; arguments replace them, so a deployment's own STUN
// endpoint can be checked with e.g. "go run ./scripts/network-lab/ipv6-stun
// 240e:...:3478" or a hostname that answers AAAA.
var defaultServers = []string{
	"stun.cloudflare.com:3478",
	"stun.l.google.com:19302",
}

func main() {
	servers := defaultServers
	if len(os.Args) > 1 {
		servers = os.Args[1:]
	}
	addresses := localIPv6()
	if len(addresses) == 0 {
		fmt.Println("no usable local IPv6 address")
		return
	}
	for _, address := range addresses {
		fmt.Printf("local %s on %s\n", address.addr, address.name)
	}
	var destinations []*net.UDPAddr
	for _, server := range servers {
		ip, err := lookupIPv6(server)
		if err != nil {
			fmt.Printf("server %s: resolve failed: %v\n", server, err)
			continue
		}
		destinations = append(destinations, &net.UDPAddr{IP: ip, Port: portOf(server)})
	}
	for _, address := range addresses {
		for _, destination := range destinations {
			probe(address, destination)
		}
		if len(destinations) > 1 {
			probeSameSocket(address, destinations)
		}
	}
}

// probeSameSocket sends both Binding requests from one socket. Equal mapped
// ports mean endpoint-independent mapping: one srflx is valid for any peer.
func probeSameSocket(address localAddress, destinations []*net.UDPAddr) {
	connection, err := net.ListenUDP("udp6", &net.UDPAddr{IP: address.addr, Port: 0})
	if err != nil {
		fmt.Printf("  == same socket from %s: listen failed: %v\n", address.addr, err)
		return
	}
	defer connection.Close()
	local := connection.LocalAddr().(*net.UDPAddr)
	for _, destination := range destinations {
		if _, err := connection.WriteToUDP(stun.MustBuild(stun.TransactionID, stun.BindingRequest).Raw, destination); err != nil {
			fmt.Printf("  == same socket -> %s: send failed: %v\n", destination, err)
			continue
		}
		_ = connection.SetReadDeadline(time.Now().Add(3 * time.Second))
		buffer := make([]byte, 1500)
		n, sender, err := connection.ReadFromUDP(buffer)
		if err != nil {
			fmt.Printf("  == same socket -> %s: no response: %v\n", destination, err)
			continue
		}
		message := &stun.Message{Raw: buffer[:n]}
		if err := message.Decode(); err != nil {
			continue
		}
		var mapped stun.XORMappedAddress
		if err := mapped.GetFrom(message); err != nil {
			continue
		}
		fmt.Printf("  == same socket %s:%d -> %s: mapped %s:%d\n",
			local.IP, local.Port, sender, mapped.IP, mapped.Port)
	}
}

type localAddress struct {
	name string
	addr net.IP
}

func localIPv6() []localAddress {
	var result []localAddress
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, networkInterface := range interfaces {
		if networkInterface.Flags&net.FlagUp == 0 || networkInterface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := networkInterface.Addrs()
		if err != nil {
			continue
		}
		for _, value := range addrs {
			ip, _, err := net.ParseCIDR(value.String())
			if err != nil || ip.To4() != nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
				continue
			}
			// Prefer the stable EUI-64/stable address: skip temporary ones is not
			// reliably detectable here, so print every address and let the run show it.
			result = append(result, localAddress{name: networkInterface.Name, addr: ip})
		}
	}
	return result
}

func lookupIPv6(server string) (net.IP, error) {
	host, _, err := net.SplitHostPort(server)
	if err != nil {
		return nil, err
	}
	// A literal keeps working when DNS has no AAAA of its own.
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() != nil {
			return nil, errors.New("IPv4 literal has no IPv6 destination")
		}
		return ip, nil
	}
	addresses, err := net.DefaultResolver.LookupIP(context.Background(), "ip6", host)
	if err != nil {
		return nil, err
	}
	if len(addresses) == 0 {
		return nil, errors.New("no AAAA record")
	}
	return addresses[0], nil
}

func portOf(server string) int {
	_, port, _ := net.SplitHostPort(server)
	var value int
	fmt.Sscanf(port, "%d", &value)
	return value
}

func probe(address localAddress, server *net.UDPAddr) {
	connection, err := net.DialUDP("udp6", &net.UDPAddr{IP: address.addr, Port: 0}, server)
	if err != nil {
		fmt.Printf("  -> %s from %s: dial failed: %v\n", server, address.addr, err)
		return
	}
	defer connection.Close()
	local := connection.LocalAddr().(*net.UDPAddr)
	request := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	started := time.Now()
	_, err = connection.Write(request.Raw)
	if err != nil {
		fmt.Printf("  -> %s from %s:%d: send failed: %v\n", server, local.IP, local.Port, err)
		return
	}
	_ = connection.SetReadDeadline(time.Now().Add(3 * time.Second))
	buffer := make([]byte, 1500)
	n, err := connection.Read(buffer)
	if err != nil {
		fmt.Printf("  -> %s from %s:%d: no response: %v\n", server, local.IP, local.Port, err)
		return
	}
	message := &stun.Message{Raw: buffer[:n]}
	if err := message.Decode(); err != nil {
		fmt.Printf("  -> %s from %s:%d: bad response: %v\n", server, local.IP, local.Port, err)
		return
	}
	var mapped stun.XORMappedAddress
	if err := mapped.GetFrom(message); err != nil {
		fmt.Printf("  -> %s from %s:%d: %s without XOR-MAPPED-ADDRESS: %v\n", server, local.IP, local.Port, message.Type, err)
		return
	}
	preserved := mapped.Port == local.Port
	fmt.Printf("  -> %s from %s:%d: mapped %s:%d in %s portPreserved=%v\n",
		server, local.IP, local.Port, mapped.IP, mapped.Port,
		time.Since(started).Round(time.Millisecond), preserved)
}
