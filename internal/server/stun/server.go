// Package stun owns the UDP listeners for in-process STUN discovery.
package stun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/pion/logging"
	"github.com/pion/turn/v5"
)

type Server struct {
	*turn.Server
	Addresses []net.Addr
}

// Listen binds the ordinary endpoint or the three-destination NAT survey on
// IPv4, optionally beside one IPv6 endpoint. The caller closes the returned
// server with the application lifecycle.
func Listen(ctx context.Context, addresses4, addresses6 []string) (*Server, error) {
	if len(addresses4) != 1 && len(addresses4) != 3 {
		return nil, errors.New("STUN requires one or three IPv4 UDP listeners")
	}
	if len(addresses6) > 1 {
		return nil, errors.New("STUN accepts at most one IPv6 UDP listener")
	}
	type listener struct{ network, address string }
	requested := make([]listener, 0, len(addresses4)+len(addresses6))
	for _, address := range addresses4 {
		requested = append(requested, listener{network: "udp4", address: address})
	}
	for _, address := range addresses6 {
		requested = append(requested, listener{network: "udp6", address: address})
	}
	var listeners []turn.PacketConnConfig
	var bound []net.Addr
	closeListeners := func() {
		for _, listener := range listeners {
			_ = listener.PacketConn.Close()
		}
	}
	for _, request := range requested {
		connection, err := (&net.ListenConfig{}).ListenPacket(ctx, request.network, request.address)
		if err != nil {
			closeListeners()
			return nil, fmt.Errorf("%s STUN listener %s: %w", request.network, request.address, err)
		}
		listeners = append(listeners, turn.PacketConnConfig{PacketConn: connection})
		bound = append(bound, connection.LocalAddr())
	}
	logger := logging.NewDefaultLoggerFactory()
	// Library packet logs include remote addresses; do not export them.
	logger.Writer = io.Discard
	server, err := turn.NewServer(turn.ServerConfig{
		PacketConnConfigs: listeners,
		LoggerFactory:     logger,
		// No AuthHandler or relay generator: Pion's STUN-only mode.
	})
	if err != nil {
		closeListeners()
		return nil, err
	}
	return &Server{Server: server, Addresses: bound}, nil
}
