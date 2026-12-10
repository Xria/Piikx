package mediaedge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/app/lan"
	"github.com/TNTcraftHIM/Piik/internal/app/portmapping"
	"github.com/TNTcraftHIM/Piik/internal/diagnostics"
	"github.com/TNTcraftHIM/Piik/internal/media/forwarding"
	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/pion/webrtc/v4"
	"golang.org/x/sync/singleflight"
)

const stunSurveyTimeout = 5 * time.Second

type socketScope uint8

const (
	systemSocket socketScope = iota
	localSocket
	peerSocket
)

// Each physical connection owns its UDP listeners: Pion's UDP mux cannot
// distinguish concurrent DTLS/SRTP sessions with the same remote IP:port.
// Discovery and media share the listeners, which are retained on ICE restart.
type iceSocket struct {
	engine          *Engine
	scope           socketScope
	mux             *ice.UDPMuxDefault
	mux6            *ice.UDPMuxDefault
	iceMux          ice.UDPMux
	allowedLocalIPs map[netip.Addr]struct{}
	localPort       int
	localPort6      int
	portMapping     *portmapping.Mapping
	ctx             context.Context
	cancel          context.CancelFunc
	closeOnce       sync.Once
	punchedPeer     *net.UDPAddr
}

func (engine *Engine) socketBindAddress(scope socketScope) (string, error) {
	if scope != peerSocket || engine.peerInterface == nil {
		return engine.bindAddress, nil
	}
	name := engine.peerInterface()
	if name == "" {
		return engine.bindAddress, nil
	}
	addresses, err := lan.List()
	if err != nil {
		return "", fmt.Errorf("resolve selected P2P interface: %w", err)
	}
	ip, err := lan.InterfaceIPv4(addresses, name)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(ip, "0"), nil
}

// listIPv6Addresses is the interface-enumeration seam for the degradation test.
var listIPv6Addresses = lan.ListIPv6

// socketBindAddress6 resolves the selected interface's optional IPv6 address.
// The unselected system route and every non-peer scope keep their single socket.
func (engine *Engine) socketBindAddress6(scope socketScope) (string, error) {
	if scope != peerSocket || engine.peerInterface == nil {
		return "", nil
	}
	name := engine.peerInterface()
	if name == "" {
		return "", nil
	}
	addresses, err := listIPv6Addresses()
	if err != nil {
		return "", fmt.Errorf("resolve selected P2P interface IPv6: %w", err)
	}
	ip, err := lan.InterfaceIPv6(addresses, name)
	if err != nil {
		// An interface without IPv6 only loses the additional candidate family.
		return "", nil
	}
	return net.JoinHostPort(ip, "0"), nil
}

var localBenchmarkIPv4 = netip.MustParsePrefix("198.18.0.0/15")

func isUsableLocalIPv4(raw string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(raw)
	addr = addr.Unmap()
	return addr, err == nil && addr.Is4() && !addr.IsLoopback() && !addr.IsUnspecified() &&
		!addr.IsLinkLocalUnicast() && !addr.IsLinkLocalMulticast() && !addr.IsMulticast() &&
		!localBenchmarkIPv4.Contains(addr)
}

func localBindAddresses(bindAddress string, peerInterface func() string, list func() ([]lan.Address, error)) []string {
	if address, err := net.ResolveUDPAddr("udp", bindAddress); err == nil && address.IP.IsLoopback() {
		return []string{address.String()}
	}
	binds := []string{"127.0.0.1:0"}
	addresses, err := list()
	if err != nil {
		return binds
	}
	appendBind := func(addr netip.Addr) {
		bind := netip.AddrPortFrom(addr, 0).String()
		if !slices.Contains(binds, bind) {
			binds = append(binds, bind)
		}
	}
	if peerInterface != nil {
		if name := peerInterface(); name != "" {
			if ip, err := lan.InterfaceIPv4(addresses, name); err == nil {
				if addr, ok := isUsableLocalIPv4(ip); ok {
					appendBind(addr)
				}
			}
		}
	}
	var other []netip.Addr
	for _, address := range addresses {
		addr, ok := isUsableLocalIPv4(address.Address)
		if !ok {
			continue
		}
		if addr.IsPrivate() {
			appendBind(addr)
		} else {
			other = append(other, addr)
		}
	}
	if len(binds) == 1 {
		for _, addr := range other {
			appendBind(addr)
		}
	}
	return binds
}

func (engine *Engine) newICESocket(servers []webrtc.ICEServer, scope socketScope) (*iceSocket, error) {
	if scope == localSocket {
		return engine.newLocalICESocket()
	}
	address, err := engine.socketBindAddress(scope)
	if err != nil {
		return nil, err
	}
	connection, err := engine.listenPacket("udp", address)
	if err != nil {
		return nil, errors.New("native media UDP socket is unavailable")
	}
	socket, err := engine.buildICESocket(connection, servers, scope)
	if err != nil {
		return nil, err
	}
	if scope == peerSocket {
		// IPv6 is additive: an unavailable address, bind or mux failure leaves
		// the IPv4 route, gateway mapping and punch recovery unchanged.
		socket.addIPv6Mux(engine)
	}
	return engine.registerICESocket(socket)
}

// addIPv6Mux binds the selected interface's IPv6 address beside the primary
// mux. The primary mux keeps owning localPort, gateway mapping and punching.
func (socket *iceSocket) addIPv6Mux(engine *Engine) {
	if socket == nil || socket.mux6 != nil {
		return
	}
	address, err := engine.socketBindAddress6(peerSocket)
	if err != nil {
		slog.DebugContext(socket.ctx, "piik-client", "event", "peer-media-ipv6-unavailable", diagnostics.Error(err))
		return
	}
	if address == "" {
		return
	}
	connection, err := engine.listenPacket("udp6", address)
	if err != nil {
		slog.DebugContext(socket.ctx, "piik-client", "event", "peer-media-ipv6-bind-failed", diagnostics.Error(err))
		return
	}
	mux, err := forwarding.NewUDPMux(ice.UDPMuxParams{
		Logger: diagnostics.PionLoggerFactory().NewLogger("piik-ice"), UDPConn: connection,
	}, "")
	if err != nil {
		_ = connection.Close()
		slog.DebugContext(socket.ctx, "piik-client", "event", "peer-media-ipv6-mux-failed", diagnostics.Error(err))
		return
	}
	socket.mux6 = mux
	socket.localPort6 = connection.LocalAddr().(*net.UDPAddr).Port
	socket.iceMux = ice.NewMultiUDPMuxDefault(socket.mux, socket.mux6)
}

func (engine *Engine) newLocalICESocket() (*iceSocket, error) {
	addresses := localBindAddresses(engine.bindAddress, engine.peerInterface, lan.List)
	primary, err := engine.listenPacket("udp", addresses[0])
	if err != nil {
		return nil, errors.New("native media UDP socket is unavailable")
	}
	ctx, cancel := context.WithCancel(engine.ctx)
	socket := &iceSocket{
		engine: engine, scope: localSocket, ctx: ctx, cancel: cancel,
		localPort:       primary.LocalAddr().(*net.UDPAddr).Port,
		allowedLocalIPs: make(map[netip.Addr]struct{}, len(addresses)),
	}
	logger := diagnostics.PionLoggerFactory().NewLogger("piik-ice")
	// Each mux owns its socket; a socket whose mux cannot start is closed here.
	newMux := func(conn net.PacketConn) (*ice.UDPMuxDefault, error) {
		mux, err := forwarding.NewUDPMux(ice.UDPMuxParams{Logger: logger, UDPConn: conn}, "")
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		addr, _ := netip.AddrFromSlice(conn.LocalAddr().(*net.UDPAddr).IP)
		socket.allowedLocalIPs[addr.Unmap()] = struct{}{}
		return mux, nil
	}
	socket.mux, err = newMux(primary)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("native media UDP mux: %w", err)
	}
	muxes := []ice.UDPMux{socket.mux}
	for _, address := range addresses[1:] {
		conn, err := engine.listenPacket("udp", address)
		if err == nil {
			var mux *ice.UDPMuxDefault
			if mux, err = newMux(conn); err == nil {
				muxes = append(muxes, mux)
				continue
			}
		}
		slog.DebugContext(ctx, "piik-client", "event", "local-media-bind-failed", diagnostics.Error(err))
	}
	if len(muxes) > 1 {
		socket.iceMux = ice.NewMultiUDPMuxDefault(muxes...)
	}
	return engine.registerICESocket(socket)
}

// Adoption happens before the one PeerConnection is constructed. Discovery and
// media then keep this exact socket, including any authenticated punched tuple.
// A punched IPv4 tuple never gains an IPv6 listener.
func (engine *Engine) adoptICESocket(connection net.PacketConn, servers []webrtc.ICEServer, scope socketScope) (*iceSocket, error) {
	socket, err := engine.buildICESocket(connection, servers, scope)
	if err != nil {
		return nil, err
	}
	return engine.registerICESocket(socket)
}

// buildICESocket owns the primary mux and lifecycle fields. Callers add optional
// listeners before registration, so shutdown cannot race one into a retired engine.
func (engine *Engine) buildICESocket(connection net.PacketConn, servers []webrtc.ICEServer, scope socketScope) (*iceSocket, error) {
	var punchedPeer *net.UDPAddr
	if prepared, ok := connection.(*PunchedSocket); ok {
		punchedPeer = prepared.remote
		connection = prepared.PacketConn
	}
	mux, err := forwarding.NewUDPMux(ice.UDPMuxParams{
		Logger: diagnostics.PionLoggerFactory().NewLogger("piik-ice"), UDPConn: connection,
	}, "")
	if err != nil {
		_ = connection.Close()
		return nil, fmt.Errorf("native media UDP mux: %w", err)
	}
	ctx, cancel := context.WithCancel(engine.ctx)
	local := connection.LocalAddr().(*net.UDPAddr)
	socket := &iceSocket{
		engine: engine, scope: scope, ctx: ctx, cancel: cancel,
		localPort:   local.Port,
		punchedPeer: punchedPeer,
		mux:         mux,
	}
	if engine.portMapping && scope == peerSocket && len(stunServers(servers)) > 0 {
		socket.portMapping = portmapping.Start(local.Port, local.IP)
	}
	return socket, nil
}

func (engine *Engine) registerICESocket(socket *iceSocket) (*iceSocket, error) {
	engine.mu.Lock()
	closed := engine.closed
	if !closed {
		engine.sockets[socket] = struct{}{}
	}
	engine.mu.Unlock()
	if closed {
		socket.close()
		return nil, errors.New("native media engine is closed")
	}
	return socket, nil
}

func (socket *iceSocket) udpMux() ice.UDPMux {
	if socket.iceMux != nil {
		return socket.iceMux
	}
	return socket.mux
}

func (socket *iceSocket) listenAddresses() []net.Addr {
	return socket.udpMux().GetListenAddresses()
}

func (socket *iceSocket) allowsLocalIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	_, allowed := socket.allowedLocalIPs[addr.Unmap()]
	return allowed
}

func (socket *iceSocket) settings() webrtc.SettingEngine {
	settings := socket.engine.settings
	settings.SetICEUDPMux(socket.udpMux())
	if socket.scope == localSocket {
		network := webrtc.NetworkTypeUDP4
		if socket.mux.LocalAddr().(*net.UDPAddr).IP.To4() == nil {
			network = webrtc.NetworkTypeUDP6
		}
		settings.SetNetworkTypes([]webrtc.NetworkType{network})
		settings.SetIncludeLoopbackCandidate(true)
		settings.SetIPFilter(socket.allowsLocalIP)
		settings.SetRemoteIPFilter(socket.allowsLocalIP)
	}
	return settings
}

func (socket *iceSocket) newPeerConnection() (*webrtc.PeerConnection, error) {
	return webrtc.NewAPI(
		webrtc.WithMediaEngine(socket.engine.media),
		webrtc.WithInterceptorRegistry(socket.engine.interceptors),
		webrtc.WithSettingEngine(socket.settings()),
	).NewPeerConnection(webrtc.Configuration{})
}

func (socket *iceSocket) addPunchedPeer(connection *webrtc.PeerConnection) error {
	if socket.punchedPeer == nil {
		return nil
	}
	mid := "0"
	return forwarding.AddICECandidate(connection, webrtc.ICECandidateInit{SDPMid: &mid,
		Candidate: fmt.Sprintf("candidate:sp0 1 udp 1694498815 %s %d typ srflx", socket.punchedPeer.IP, socket.punchedPeer.Port),
	})
}

func (socket *iceSocket) close() {
	if socket == nil {
		return
	}
	socket.closeOnce.Do(func() {
		socket.cancel()
		// Keep the port reserved until gateway cleanup settles: a late deletion
		// must not remove a replacement connection's mapping on a recycled port.
		if socket.portMapping != nil {
			socket.portMapping.Close()
		}
		_ = socket.udpMux().Close()
		socket.engine.mu.Lock()
		delete(socket.engine.sockets, socket)
		socket.engine.mu.Unlock()
	})
}

// ipFamily selects the socket and validation family of one STUN observation.
type ipFamily uint8

const (
	ipFamilyV4 ipFamily = iota
	ipFamilyV6
)

func (family ipFamily) String() string {
	if family == ipFamilyV6 {
		return "v6"
	}
	return "v4"
}

// lookupNetwork is the resolver query type for this family.
func (family ipFamily) lookupNetwork() string {
	if family == ipFamilyV6 {
		return "ip6"
	}
	return "ip4"
}

type mappedAddress struct {
	address string
	port    int
	// One-based position in the requested STUN list, independent of response order.
	serverIndex int
	// family and localPort identify the family and the local socket that
	// observed this mapping; candidates must publish that exact local port.
	family    ipFamily
	localPort int
}

// surveySocket returns the mux and local port an observation of this family
// must use. IPv6 prefers its own mux and otherwise reuses a dual-stack primary.
func (socket *iceSocket) surveySocket(family ipFamily) (*ice.UDPMuxDefault, int, bool) {
	if family == ipFamilyV6 && socket.mux6 != nil {
		return socket.mux6, socket.localPort6, true
	}
	local := socket.mux.LocalAddr().(*net.UDPAddr)
	switch {
	case local.IP.To4() != nil:
		// IPv4-bound primary, including 0.0.0.0: only its own family can use it.
		return socket.mux, socket.localPort, family == ipFamilyV4
	case local.IP.IsUnspecified():
		// IPv6 wildcard: Go's dual-stack socket serves either family.
		return socket.mux, socket.localPort, true
	default:
		// Specified IPv6 primary: only IPv6 can use it.
		return socket.mux, socket.localPort, family == ipFamilyV6
	}
}

func (socket *iceSocket) surveySTUN(
	ctx context.Context,
	servers []webrtc.ICEServer,
	emit func(mappedAddress),
) {
	surveyContext, cancel := context.WithTimeout(ctx, stunSurveyTimeout)
	defer cancel()
	// One survey retains its resolver even while canceled workers are settling.
	resolver := net.DefaultResolver
	// Duplicate destinations may share an observation only in this gathering.
	var queries singleflight.Group
	results := make(chan mappedAddress)
	var pending sync.WaitGroup
	index := 0
	for _, server := range servers {
		for _, rawURL := range server.URLs {
			index++
			serverIndex := index
			uri, err := stun.ParseURI(rawURL)
			if err != nil || uri.Scheme != stun.SchemeTypeSTUN ||
				uri.Proto != stun.ProtoTypeUDP || uri.Port < 1 || uri.Port > 65_535 {
				continue
			}
			for _, family := range []ipFamily{ipFamilyV4, ipFamilyV6} {
				mux, localPort, available := socket.surveySocket(family)
				if !available {
					slog.DebugContext(surveyContext, "nat-survey", "event", "socket-unavailable",
						"host", uri.Host, "serverIndex", serverIndex, "family", family.String())
					continue
				}
				// Resolve each family independently inside the same bound as its
				// Binding request; a missing record must not hide the other family.
				pending.Add(1)
				go func() {
					defer pending.Done()
					addresses, err := resolver.LookupNetIP(surveyContext, family.lookupNetwork(), uri.Host)
					if err != nil || len(addresses) == 0 {
						slog.DebugContext(surveyContext, "nat-survey", "event", "resolve-failed",
							"host", uri.Host, "family", family.String(), diagnostics.Error(err))
						return
					}
					address := net.UDPAddrFromAddrPort(netip.AddrPortFrom(addresses[0], uint16(uri.Port)))
					started := time.Now()
					mapped, err := socket.stunMapping(surveyContext, &queries, mux, address)
					if err != nil || mapped == nil || mapped.Port < 1 || mapped.Port > 65_535 ||
						(family == ipFamilyV6) != (mapped.IP.To4() == nil) {
						slog.DebugContext(surveyContext, "nat-survey", "event", "binding-failed",
							"serverPort", address.Port, "family", family.String(), "localPort", localPort,
							"durationMs", time.Since(started).Milliseconds(), diagnostics.Error(err))
						return
					}
					slog.DebugContext(surveyContext, "nat-survey", "event", "binding",
						"serverPort", address.Port, "family", family.String(), "localPort", localPort,
						"mappedAddress", diagnostics.ID(mapped.IP.String()), "mappedPort", mapped.Port,
						"durationMs", time.Since(started).Milliseconds())
					select {
					case results <- mappedAddress{address: mapped.IP.String(), port: mapped.Port,
						serverIndex: serverIndex, family: family, localPort: localPort}:
					case <-surveyContext.Done():
					}
				}()
			}
		}
	}
	go func() {
		pending.Wait()
		close(results)
	}()
	for {
		select {
		case value, ok := <-results:
			if !ok {
				return
			}
			// The consumer selects survey destinations before deduplicating
			// mappings. An ordinary response must not hide a survey observation.
			emit(value)
		case <-surveyContext.Done():
			return
		}
	}
}
