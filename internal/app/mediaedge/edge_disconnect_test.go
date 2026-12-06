package mediaedge

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/app/nativeaudio"
	"github.com/livekit/livekit-server/pkg/sfu"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// Drop only inbound datagrams so ICE loses consent while host writes still
// reach the UDP socket. SRTP leaves the RTP header visible for egress counts.
type edgeLossConn struct {
	net.PacketConn
	dropInbound atomic.Bool
	video       atomic.Uint64
	audio       atomic.Uint64
}

func (conn *edgeLossConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := conn.PacketConn.ReadFrom(p)
		if err != nil || !conn.dropInbound.Load() {
			return n, addr, err
		}
	}
}

func (conn *edgeLossConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	n, err := conn.PacketConn.WriteTo(p, addr)
	if n >= 12 && err == nil && p[0]>>6 == 2 {
		switch p[1] & 0x7f {
		case vp8PayloadType:
			conn.video.Add(1)
		case 111:
			conn.audio.Add(1)
		}
	}
	return n, err
}

func TestOutboundEdgeSuspendsRTPAndEncoderDemandUntilReconnected(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	engine, err := NewEngine(EngineOptions{BindAddress: "127.0.0.1:0", IncludeLoopback: true})
	check(err)
	t.Cleanup(func() { _ = engine.Close() })
	engine.settings.SetICETimeouts(400*time.Millisecond, 5*time.Second, 50*time.Millisecond)
	link := &edgeLossConn{}
	engine.listenPacket = func(network, address string) (net.PacketConn, error) {
		conn, err := net.ListenPacket(network, address)
		if err != nil {
			return nil, err
		}
		link.PacketConn = conn
		return link, nil
	}
	recovery := make(chan struct{}, 1)
	source, err := engine.NewSource("vp8", 1, 1, func(layers []int) {
		if len(layers) == 1 && layers[0] == -1 {
			select {
			case recovery <- struct{}{}:
			default:
			}
		}
	})
	check(err)
	t.Cleanup(func() { _ = source.Close() })
	check(source.ConfigureOutputs([]uint32{1_000_000}))
	audio, err := engine.NewAudioSource(1, 128_000)
	check(err)
	t.Cleanup(func() { _ = audio.Close() })
	states := make(chan webrtc.PeerConnectionState, 8)
	edge, err := engine.NewEdge(source, EdgeOptions{ConnectionID: "ice-outage", Audio: audio, Events: EdgeEvents{
		ConnectionState: func(state webrtc.PeerConnectionState, _ *SelectedPair, current func(webrtc.PeerConnectionState) bool) {
			if current(state) {
				states <- state
			}
		},
	}})
	check(err)
	t.Cleanup(func() { _ = edge.Close() })
	receiver := newAudioReceiver(t)
	t.Cleanup(func() { _ = receiver.Close() })
	connectEdgeToReceiver(t, edge, receiver)
	waitState := func(want webrtc.PeerConnectionState) {
		t.Helper()
		deadline := time.NewTimer(4 * time.Second)
		defer deadline.Stop()
		for {
			select {
			case state := <-states:
				if state == want {
					return
				}
			case <-deadline.C:
				t.Fatalf("timed out waiting for %s, edge is %s", want, edge.State())
			}
		}
	}
	waitState(webrtc.PeerConnectionStateConnected)
	waitSignal(t, recovery, "initial source recovery request")
	const period = 20 * time.Millisecond
	pcm := make([]byte, nativeaudio.FrameBytes)
	keyframe := append([]byte{0x10}, sfu.VP8KeyFrame8x8...)
	delta := append([]byte(nil), keyframe...)
	delta[1] |= 1
	var seq uint16
	write := func(payload []byte) {
		t.Helper()
		seq++
		check(source.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, Marker: true,
			SequenceNumber: seq, Timestamp: uint32(seq) * 1800}, Payload: payload}))
		check(audio.WritePCM(pcm, period))
	}
	awaitMedia := func(video, audio uint64) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for link.video.Load() == video || link.audio.Load() == audio {
			if time.Now().After(deadline) {
				t.Fatalf("RTP did not progress: video %d to %d, audio %d to %d, output=%+v",
					video, link.video.Load(), audio, link.audio.Load(), edge.transport.Output.State())
			}
			write(keyframe)
			time.Sleep(period)
		}
	}
	awaitMedia(0, 0)
	link.dropInbound.Store(true)
	waitState(webrtc.PeerConnectionStateDisconnected)
	// A queued feedback callback cannot reinstall an allocation while suspended.
	edge.transport.OnTransportCCFeedback(nil, &rtcp.TransportLayerCC{})
	state := edge.transport.Output.State()
	plan, err := source.BeginFrame(0)
	check(err)
	if !state.Paused || state.VideoBudget != 0 || edge.transport.RequiredActiveCount() != 0 || plan.Active[0] {
		t.Fatalf("disconnected edge retained encoder demand: state=%+v plan=%+v", state, plan)
	}
	videoBefore, audioBefore := link.video.Load(), link.audio.Load()
	for range 5 {
		write(keyframe)
		time.Sleep(period)
	}
	if link.video.Load() != videoBefore || link.audio.Load() != audioBefore {
		t.Fatal("disconnected edge wrote RTP to its UDP socket")
	}
	link.dropInbound.Store(false)
	waitState(webrtc.PeerConnectionStateConnected)
	waitSignal(t, recovery, "reconnected source recovery request")
	plan, err = source.BeginFrame(period)
	check(err)
	budget, _ := edge.transport.TargetBitrate()
	if !plan.Active[0] || edge.transport.Output.State().VideoBudget != int64(budget) {
		t.Fatalf("reconnected edge did not restore its encoder demand: %+v", plan)
	}
	write(delta)
	time.Sleep(period)
	if link.video.Load() != videoBefore || link.audio.Load() <= audioBefore {
		t.Fatal("video did not wait for recovery, or audio did not resume on the same edge")
	}
	awaitMedia(videoBefore, link.audio.Load())
}
