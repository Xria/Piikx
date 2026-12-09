package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

const natPredictionBasePort = 3478

// natPredictionAuxiliaryPorts are the two listeners a NAT-prediction STUN
// deployment binds beside the base port; their answers reveal the peer's
// port-allocation stride.
var natPredictionAuxiliaryPorts = [...]int{natPredictionBasePort + 1, natPredictionBasePort + 2}

func stunListenAddresses(host string, prediction bool) ([]string, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		host = "0.0.0.0"
	}
	address := net.ParseIP(host)
	if address == nil || address.To4() == nil || strings.ContainsRune(host, ':') {
		return nil, fmt.Errorf("STUN_LISTEN_HOST must be an IPv4 address")
	}
	listeners := []string{net.JoinHostPort(host, strconv.Itoa(natPredictionBasePort))}
	if prediction {
		for _, port := range natPredictionAuxiliaryPorts {
			listeners = append(listeners, net.JoinHostPort(host, strconv.Itoa(port)))
		}
	}
	return listeners, nil
}

// stunListenAddresses6 derives the optional IPv6 listener. Empty disables it.
func stunListenAddresses6(host string) ([]string, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, nil
	}
	address, err := netip.ParseAddr(host)
	if err != nil || !address.Is6() || address.Is4In6() || address.Zone() != "" ||
		address.IsMulticast() || address.IsLinkLocalUnicast() {
		return nil, errors.New(
			"STUN_LISTEN_HOST6 must be an IPv6 address without a zone, IPv4 mapping, multicast, or link-local scope")
	}
	return []string{net.JoinHostPort(address.String(), strconv.Itoa(natPredictionBasePort))}, nil
}

// natPredictionBaseAuthority returns the hostname of the first STUN authority
// on UDP 3478 and whether it is an IPv6 literal. Auxiliary ports are derived
// from an IPv4 base only.
func natPredictionBaseAuthority(stunURLs []string) (hostname string, ipv6Literal bool, ok bool) {
	for _, stunURL := range stunURLs {
		authorityText := stunURL[strings.IndexByte(stunURL, ':')+1:]
		authority, err := url.Parse("http://" + authorityText)
		if err != nil || authority.Hostname() == "" {
			continue
		}
		port := authority.Port()
		if port != "" {
			number, err := strconv.Atoi(port)
			if err != nil || number != natPredictionBasePort {
				continue
			}
		}
		hostname = strings.ToLower(authority.Hostname())
		return hostname, strings.Contains(hostname, ":"), true
	}
	return "", false, false
}

// NATPredictionStunURLs returns the two auxiliary listeners derived from the
// first ordinary STUN authority on UDP 3478; an IPv6 base derives none.
func NATPredictionStunURLs(stunURLs []string) []string {
	hostname, ipv6Literal, ok := natPredictionBaseAuthority(stunURLs)
	if !ok || ipv6Literal {
		return nil
	}
	derived := make([]string, 0, len(natPredictionAuxiliaryPorts))
	for _, auxiliaryPort := range natPredictionAuxiliaryPorts {
		derived = append(derived, fmt.Sprintf("stun:%s:%d", hostname, auxiliaryPort))
	}
	return derived
}

func IceConfig(c Config) protocol.IceConfig {
	// A configured empty list (Local without prediction) is kept as-is; only an
	// absent one is derived, so nil and empty differ here.
	prediction := c.NATPredictionSTUNURLs
	if prediction == nil {
		prediction = NATPredictionStunURLs(c.STUNURLs)
	}
	config := protocol.IceConfig{
		IceServers:            []protocol.IceServer{},
		NatPredictionStunURLs: []string{},
	}
	if len(c.STUNURLs) > 0 {
		config.IceServers = []protocol.IceServer{
			{URLs: protocol.IceServerURLList(append([]string{}, c.STUNURLs...)...)},
		}
	}
	if c.NATPredictionEnabled {
		config.NatPredictionStunURLs = append([]string{}, prediction...)
	}
	return config
}
