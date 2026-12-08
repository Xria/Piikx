package forwarding

import (
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/livekit/livekit-server/pkg/sfu/bwe"
	"github.com/livekit/livekit-server/pkg/sfu/ccutils"
	"github.com/livekit/livekit-server/pkg/sfu/pacer"
	packetpacer "github.com/livekit/mediatransportutil/pkg/pacer"
	"github.com/livekit/protocol/logger"
	"github.com/pion/rtp"
)

// EgressStats counts packets written or discarded by the shared video pacer.
type EgressStats struct {
	// Drops include canceled probe padding and queued packets retired at close.
	Packets, RTPBytes, DroppedPackets uint64
}

const pacingHeadroom = 1.5

func cappedBitrate(bitrate, cap int64) int64 {
	if cap > 0 {
		return min(bitrate, cap)
	}
	return bitrate
}

func cappedProbeGoal(goal ccutils.ProbeClusterGoal, cap int64) ccutils.ProbeClusterGoal {
	goal.AvailableBandwidthBps = int(cappedBitrate(int64(goal.AvailableBandwidthBps), cap))
	if cap > 0 && int64(goal.DesiredBps) > cap {
		goal.DesiredBps = int(cap)
		goal.DesiredBytes = int(float64(cap) * goal.Duration.Seconds() / 8)
	}
	return goal
}

// The SDK owns packet timing; bounded tickets keep original packet ownership
// here until a ticket sends or Stop retires it. SFU's unpaced writer assumes
// already-paced input, which does not hold for locally encoded whole frames.
type boundedPacer struct {
	packetpacer.Pacer
	sender  *pacer.Base
	recycle *pacer.Base
	bitrate atomic.Int64
	rateMu  sync.Mutex
	cap     int64
	mu      sync.Mutex
	pending map[*pacedPacket]struct{}
	limit   int
	closed  bool
	packets atomic.Uint64
	bytes   atomic.Uint64
	dropped atomic.Uint64
	last    atomic.Int64
}

func newPacedQueue(log logger.Logger, limit int, bitrate, cap int64, estimator bwe.BWE) *boundedPacer {
	// A 3 ms service interval spreads native frame bursts across shallow network
	// queues. Pion's 1.5 pacing headroom gives whole frames room to drain.
	// The SDK's 200 ms drain target prevents a stale low estimate from trapping
	// already encoded frames for seconds.
	bitrate = cappedBitrate(bitrate, cap)
	queue := newBoundedPacer(packetpacer.NewPacerLeakyBucket(3*time.Millisecond,
		int(float64(bitrate)*pacingHeadroom), 200*time.Millisecond, log), log, limit, estimator)
	queue.cap = cap
	queue.bitrate.Store(bitrate)
	return queue
}

func newBoundedPacer(packetPacer packetpacer.Pacer, log logger.Logger, limit int, estimator bwe.BWE) *boundedPacer {
	packetPacer.Start()
	return &boundedPacer{
		Pacer:   packetPacer,
		sender:  pacer.NewBase(log, estimator),
		recycle: pacer.NewBase(log, nil),
		pending: make(map[*pacedPacket]struct{}),
		limit:   limit,
	}
}

func (queue *boundedPacer) SetBitrate(bitrate int) {
	queue.rateMu.Lock()
	defer queue.rateMu.Unlock()
	queue.setBitrateLocked(int64(bitrate))
}

func (queue *boundedPacer) setCap(bitrate, cap int64) {
	queue.rateMu.Lock()
	defer queue.rateMu.Unlock()
	queue.cap = cap
	queue.setBitrateLocked(bitrate)
}

func (queue *boundedPacer) setBitrateLocked(bitrate int64) {
	bitrate = cappedBitrate(bitrate, queue.cap)
	queue.bitrate.Store(bitrate)
	queue.Pacer.SetBitrate(int(float64(bitrate) * pacingHeadroom))
}

func (queue *boundedPacer) Enqueue(packet *pacer.Packet) {
	queue.mu.Lock()
	if queue.closed || len(queue.pending) >= queue.limit {
		queue.mu.Unlock()
		queue.dropped.Add(1)
		queue.discard(packet)
		return
	}
	ticket := &pacedPacket{owner: queue, packet: packet}
	queue.pending[ticket] = struct{}{}
	// The SDK reads the cloned header and payload length, then writes through the
	// ticket. Only our sender reads payload bytes or assigns TWCC identity;
	// cancellation can release its pools before the scheduling ticket is visited.
	header := packet.Header.Clone()
	proxy := &packetpacer.Packet{Header: &header, Payload: packet.Payload, Writer: ticket.WriteRTP}
	// The SDK counts header and payload, but omits RTP padding. This proxy is
	// only a scheduling ticket; the original packet owns serialization below.
	if header.PaddingSize > 0 {
		proxy.Payload = make([]byte, len(packet.Payload)+int(header.PaddingSize))
	}
	queue.mu.Unlock()
	queue.Pacer.Enqueue(proxy)
}

func (queue *boundedPacer) discard(packet *pacer.Packet) {
	packet.WriteStream = closedPacketWriter{}
	// Base owns all header/payload/packet pool returns, including failed writes.
	_, _ = queue.recycle.SendPacket(packet)
}

func (queue *boundedPacer) cancelProbes(id ccutils.ProbeClusterId) {
	queue.mu.Lock()
	var packets []*pacer.Packet
	for ticket := range queue.pending {
		if ticket.packet != nil && ticket.packet.IsProbe && ticket.packet.ProbeClusterId == id {
			packets = append(packets, ticket.packet)
			ticket.packet = nil
			// The scheduling proxy still occupies the library queue. Keep its
			// admission slot charged until that proxy is actually dequeued.
		}
	}
	queue.mu.Unlock()
	for _, packet := range packets {
		queue.dropped.Add(1)
		queue.discard(packet)
	}
}

func (queue *boundedPacer) SetPacerProbeObserverListener(listener pacer.PacerProbeObserverListener) {
	queue.sender.SetPacerProbeObserverListener(listener)
}

func (queue *boundedPacer) StartProbeCluster(info ccutils.ProbeClusterInfo) {
	queue.rateMu.Lock()
	defer queue.rateMu.Unlock()
	info.Goal = cappedProbeGoal(info.Goal, queue.cap)
	queue.sender.StartProbeCluster(info)
	// The allocator has already added probe overage to the desired rate.
	queue.Pacer.SetBitrate(info.Goal.DesiredBps)
}

func (queue *boundedPacer) EndProbeCluster(id ccutils.ProbeClusterId) ccutils.ProbeClusterInfo {
	queue.rateMu.Lock()
	defer queue.rateMu.Unlock()
	queue.Pacer.SetBitrate(int(float64(queue.bitrate.Load()) * pacingHeadroom))
	return queue.sender.EndProbeCluster(id)
}

func (queue *boundedPacer) Stop() {
	queue.mu.Lock()
	if queue.closed {
		queue.mu.Unlock()
		return
	}
	queue.closed = true
	packets := make([]*pacer.Packet, 0, len(queue.pending))
	for ticket := range queue.pending {
		if ticket.packet != nil {
			packets = append(packets, ticket.packet)
		}
		ticket.packet = nil
	}
	clear(queue.pending)
	queue.Pacer.Stop()
	queue.mu.Unlock()
	for _, packet := range packets {
		queue.dropped.Add(1)
		queue.discard(packet)
	}
}

func (queue *boundedPacer) TimeSinceLastSentPacket() time.Duration {
	return time.Since(time.Unix(0, queue.last.Load()))
}

func (queue *boundedPacer) stats() EgressStats {
	return EgressStats{Packets: queue.packets.Load(), RTPBytes: queue.bytes.Load(), DroppedPackets: queue.dropped.Load()}
}

func (queue *boundedPacer) pendingCount() int {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	return len(queue.pending)
}

type pacedPacket struct {
	owner  *boundedPacer
	packet *pacer.Packet
}

func (ticket *pacedPacket) WriteRTP(*rtp.Header, []byte) (int, error) {
	queue := ticket.owner
	queue.mu.Lock()
	packet := ticket.packet
	ticket.packet = nil
	delete(queue.pending, ticket)
	queue.mu.Unlock()
	if packet == nil {
		return 0, io.ErrClosedPipe
	}
	written, err := queue.sender.SendPacket(packet)
	if err == nil && written > 0 {
		queue.packets.Add(1)
		queue.bytes.Add(uint64(written))
		queue.last.Store(time.Now().UnixNano())
	}
	return written, err
}

func (*pacedPacket) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

type closedPacketWriter struct{}

func (closedPacketWriter) WriteRTP(*rtp.Header, []byte) (int, error) { return 0, io.ErrClosedPipe }
func (closedPacketWriter) Write([]byte) (int, error)                 { return 0, io.ErrClosedPipe }
