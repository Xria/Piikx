// Package forwarding adapts mature RTP forwarding components without owning
// room authority, capture or a second congestion controller.
package forwarding

import (
	"io"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/livekit/livekit-server/pkg/sfu"
	"github.com/livekit/livekit-server/pkg/sfu/buffer"
	"github.com/livekit/livekit-server/pkg/sfu/bwe"
	"github.com/livekit/protocol/livekit"
	"github.com/pion/webrtc/v4"
)

// Output owns allocation for one video stream on one child connection. Its
// physical owner closes it; budget changes and upstream events do not create
// another scheduler. Do not attach a StreamAllocator to the same DownTrack.
type Output struct {
	*sfu.DownTrack
	mu               sync.Mutex
	writeMu          sync.Mutex
	rawTarget        int64
	cap              int64
	capReductionRaw  int64
	current          int32
	allocation       sfu.VideoAllocation
	hasAllocation    bool
	closed           bool
	feedbackObserved func() bool
	congestionState  func() bwe.CongestionState
	onActivity       func()
	onDemandChanged  func()
}

// Snapshot is read by the parent at its input-frame boundary. Current means
// accepted for forwarding, not remotely decoded. Prepare admits codec work,
// not network delivery, from the latest supplied budget (initial or observed).
// Its caller gates observed-only decisions with Transport.TargetBitrate.
// -1 means no selected layer.
type Snapshot struct {
	Prepare, Target, Requested, Current int32
	Paused                              bool
	// VideoBudget is the effective budget for this connection's tracked video.
	// It is codec input, not a claim that this bitrate is available or delivered.
	VideoBudget int64
}

func NewOutput(track *sfu.DownTrack, budget int64) *Output {
	return &Output{DownTrack: track, rawTarget: max(budget, 0), current: -1}
}

func (output *Output) SetBudget(budget int64) {
	output.mu.Lock()
	defer output.mu.Unlock()
	previous := output.rawTarget
	budget = max(budget, 0)
	output.rawTarget = budget
	reduced := output.videoBudget() < cappedBitrate(previous, output.cap)
	output.reconcileLocked(reduced)
}

func (output *Output) setCap(cap int64) {
	output.mu.Lock()
	defer output.mu.Unlock()
	before := output.videoBudget()
	output.cap = cap
	reduced := output.videoBudget() < before
	if reduced {
		output.capReductionRaw = output.rawTarget
	} else if cap == 0 {
		output.capReductionRaw = 0
	}
	output.reconcileLocked(reduced)
}

// videoBudget requires output.mu.
func (output *Output) videoBudget() int64 {
	return cappedBitrate(output.rawTarget, output.cap)
}

func (output *Output) Reconcile() {
	output.mu.Lock()
	defer output.mu.Unlock()
	output.reconcileLocked(false)
}

func (output *Output) reconcileLocked(budgetReduced bool) {
	defer output.notifyDemand()
	if output.closed {
		return
	}
	budget := output.videoBudget()
	if budget == 0 {
		output.capReductionRaw = 0
		output.current = -1
		output.allocation = output.Pause()
		output.hasAllocation = true
		return
	}
	available, rates := output.Receiver().GetLayeredBitrate()
	if len(available) > 0 {
		// Availability can precede LiveKit's asynchronous discovery notification.
		// Apply that observed layer before allocation can invalidate its target.
		output.DownTrack.UpTrackMaxPublishedLayerChange(slices.Max(available))
	}
	measured := false
	for _, layer := range available {
		if rates[layer][0] > 0 {
			measured = true
			break
		}
	}
	congestion := bwe.CongestionStateNone
	if output.congestionState != nil {
		congestion = output.congestionState()
	}
	if (!output.hasAllocation && !measured) || (output.feedbackObserved != nil && !output.feedbackObserved()) {
		if len(available) > 0 {
			// Source history is not this new connection's capacity. Bootstrap
			// through the library until video can establish real feedback;
			// pausing against the initial estimate would prevent that feedback.
			output.allocation = output.AllocateOptimal(false, congestion == bwe.CongestionStateEarlyWarning)
			output.hasAllocation = true
		}
		return
	}
	maximum := output.MaxLayer()
	target := output.allocation.TargetLayer
	targetAllowed := target.IsValid() && target.Spatial <= maximum.Spatial && target.Temporal <= maximum.Temporal &&
		slices.Contains(available, target.Spatial)
	holdTarget := false
	if output.capReductionRaw > 0 {
		if output.hasAllocation && targetAllowed && target.Spatial > 0 && congestion != bwe.CongestionStateCongested {
			ceiling := layerCeiling(output.Receiver(), target.Spatial)
			rate := rates[target.Spatial][target.Temporal]
			holdTarget = ceiling > 0 && ceiling <= budget && (rate == 0 || rate > budget) &&
				(output.rawTarget >= output.capReductionRaw || output.rawTarget >= rate)
			// A falling network estimate can invalidate the hold even when the
			// cap still binds. Recheck the allocation against the actual budget.
			budgetReduced = budgetReduced || (output.rawTarget < output.capReductionRaw && !holdTarget)
		}
		if !holdTarget {
			output.capReductionRaw = 0
		}
	}
	if !measured && targetAllowed {
		return
	}
	if !budgetReduced && output.hasAllocation && congestion != bwe.CongestionStateCongested && targetAllowed &&
		rates[target.Spatial][target.Temporal] == 0 {
		// An active layer's missing rate window does not revoke its allocation.
		// Retain that target rather than optimally allocating a different layer.
		return
	}
	output.ProvisionalAllocatePrepare()
	remaining := budget
	retained := buffer.InvalidLayer
	if (!budgetReduced || holdTarget) && output.hasAllocation && congestion != bwe.CongestionStateCongested {
		// Match the library's cooperative allocation: changed source measurements
		// alone retain a valid target. A lower budget or confirmed congestion
		// constrains it again. Larger outputs still need available headroom.
		transition := output.ProvisionalAllocateGetCooperativeTransition(false)
		if transition.From.IsValid() && transition.From == transition.To {
			if holdTarget && transition.To == target {
				// The encoder has a lower ceiling; the measured window still
				// includes older packets. Keep LiveKit's cooperative target.
				output.allocation = output.ProvisionalAllocateCommit()
				return
			}
			retained = transition.To
			remaining -= output.BandwidthRequested()
		} else {
			output.ProvisionalAllocateReset()
		}
	}
	controlled, ok := output.Receiver().(interface{ RateControlled(int32) bool })
	keepLowest := ok && controlled.RateControlled(0) && slices.Contains(available, int32(0))
	for spatial := int32(0); spatial <= maximum.Spatial; spatial++ {
		for temporal := int32(0); temporal <= maximum.Temporal; temporal++ {
			layer := buffer.VideoLayer{Spatial: spatial, Temporal: temporal}
			if retained.IsValid() && !layer.GreaterThan(retained) {
				continue
			}
			_, used := output.ProvisionalAllocate(remaining,
				layer, !(keepLowest && spatial == 0), false)
			remaining -= used
		}
	}
	// Only a live local encoder can follow this child's budget below the current
	// lowest-layer measurement; raw forwarding retains the library pause policy.
	output.allocation = output.ProvisionalAllocateCommit()
	output.hasAllocation = true
}

func (output *Output) State() Snapshot {
	output.mu.Lock()
	defer output.mu.Unlock()
	if output.closed {
		return Snapshot{Prepare: -1, Target: -1, Requested: -1, Current: -1, Paused: true}
	}
	prepare := int32(-1)
	budget := output.videoBudget()
	receiver := output.Receiver()
	layers := buffer.GetVideoLayersForMimeType(receiver.Mime(), receiver.TrackInfo())
	maximum := output.MaxLayer().Spatial
	lowest := int32(-1)
	for _, layer := range layers {
		if layer.SpatialLayer >= 0 && layer.SpatialLayer < int32(len(layers)) &&
			layer.SpatialLayer <= maximum && layer.Bitrate > 0 {
			if lowest < 0 || layer.SpatialLayer < lowest {
				lowest = layer.SpatialLayer
			}
			if int64(layer.Bitrate) <= budget {
				prepare = max(prepare, layer.SpatialLayer)
			}
		}
	}
	// Below the lowest ceiling, keep one codec output eligible for rate control;
	// otherwise pausing would retire the output needed to recover delivery.
	if prepare < 0 && budget > 0 {
		prepare = lowest
	}
	if !output.hasAllocation {
		return Snapshot{Prepare: prepare, Target: -1, Requested: -1, Current: output.current, VideoBudget: budget}
	}
	return Snapshot{
		Prepare: prepare,
		Target:  output.allocation.TargetLayer.Spatial, Requested: output.allocation.RequestLayerSpatial,
		Current: output.current, Paused: !output.allocation.TargetLayer.IsValid(), VideoBudget: budget,
	}
}

func (output *Output) probeDemand() (int64, int64) {
	output.mu.Lock()
	defer output.mu.Unlock()
	if output.closed || !output.hasAllocation {
		return 0, 0
	}
	usage := output.BandwidthRequested()
	if output.cap > 0 && output.rawTarget >= output.cap {
		return 0, usage
	}
	budget := output.videoBudget()
	// A live encoder can adapt below its current logical layer's ceiling. That
	// unmet demand exists even without a higher layer; raw forwarding cannot
	// consume it. Restore it before exploring a larger spatial output.
	if ceiling := cappedBitrate(controlledLayerCeiling(output.Receiver(), output.allocation.TargetLayer.Spatial), output.cap); ceiling > budget {
		return max(ceiling-usage, 0), usage
	}
	if transition, available := output.GetNextHigherTransition(false); available {
		if output.cap > 0 {
			return max(min(transition.BandwidthDelta, output.cap-usage), 0), usage
		}
		return transition.BandwidthDelta, usage
	}
	// Dormant ceilings are desired demand only. They never enter the receiver's
	// measured bitrate table or authorize forwarding an unavailable layer.
	next, desired := int32(buffer.DefaultMaxLayerSpatial+1), int64(0)
	layers := buffer.GetVideoLayersForMimeType(output.Receiver().Mime(), output.Receiver().TrackInfo())
	for _, layer := range layers {
		ceiling := cappedBitrate(int64(layer.Bitrate), output.cap)
		if layer.SpatialLayer > output.allocation.TargetLayer.Spatial && layer.SpatialLayer <= output.MaxLayer().Spatial &&
			layer.SpatialLayer < next && ceiling > budget {
			next, desired = layer.SpatialLayer, ceiling
		}
	}
	return max(desired-usage, 0), usage
}

// BandwidthLimited includes a live encoder restricted inside its current layer.
// Packet-rate variation alone is not an allocation or congestion decision.
func (output *Output) BandwidthLimited() bool {
	output.mu.Lock()
	defer output.mu.Unlock()
	if output.closed {
		return false
	}
	if output.cap > 0 {
		if output.congestionState != nil && output.congestionState() == bwe.CongestionStateCongested {
			return true
		}
		if !output.hasAllocation || output.rawTarget >= output.cap {
			return false
		}
		receiver := output.Receiver()
		maximum := output.MaxLayer().Spatial
		for _, layer := range buffer.GetVideoLayersForMimeType(receiver.Mime(), receiver.TrackInfo()) {
			if layer.SpatialLayer >= 0 && layer.SpatialLayer <= maximum && int64(layer.Bitrate) > output.rawTarget {
				return true
			}
		}
		return false
	}
	return output.hasAllocation && (output.IsDeficient() ||
		controlledLayerCeiling(output.Receiver(), output.allocation.TargetLayer.Spatial) > output.rawTarget)
}

func controlledLayerCeiling(receiver sfu.TrackReceiver, spatial int32) int64 {
	controlled, ok := receiver.(interface{ RateControlled(int32) bool })
	if !ok || !controlled.RateControlled(spatial) {
		return 0
	}
	return layerCeiling(receiver, spatial)
}

func layerCeiling(receiver sfu.TrackReceiver, spatial int32) int64 {
	for _, layer := range buffer.GetVideoLayersForMimeType(receiver.Mime(), receiver.TrackInfo()) {
		if layer.SpatialLayer == spatial {
			return int64(layer.Bitrate)
		}
	}
	return 0
}

func (output *Output) WriteRTP(packet *buffer.ExtPacket, layer int32) int32 {
	return output.writeRTP(packet, layer, nil)
}

func (output *Output) writeRTP(packet *buffer.ExtPacket, layer int32, receiver sfu.TrackReceiver) int32 {
	if output.onActivity != nil {
		output.onActivity()
	}
	output.writeMu.Lock()
	defer output.writeMu.Unlock()
	if receiver != nil && output.Receiver() != receiver {
		return 0
	}
	output.mu.Lock()
	paused := output.closed || output.rawTarget == 0
	output.mu.Unlock()
	if paused {
		return 0
	}
	// DownTrack listeners may read State; never hold its mutex during callbacks.
	written := output.DownTrack.WriteRTP(packet, layer)
	if written > 0 && packet.Packet.Marker {
		output.mu.Lock()
		if !output.closed && output.rawTarget > 0 {
			output.current = layer
		}
		output.mu.Unlock()
		output.notifyDemand()
	}
	return written
}

// SetReceiver registers its raw DownTrack; retain the complete output wrapper
// and reject callbacks already in flight from a detached receiver.
type outputReceiver struct {
	*Source
	output   *Output
	attached bool
}

func (receiver *outputReceiver) AddDownTrack(sfu.TrackSender) error {
	if !receiver.attached {
		return nil
	}
	sender := &outputSourceSender{Output: receiver.output, receiver: receiver}
	sender.registering.Store(true)
	err := receiver.Source.AddDownTrack(sender)
	sender.reportMu.Lock()
	sender.registering.Store(false)
	sender.reportMu.Unlock()
	return err
}

type outputSourceSender struct {
	*Output
	receiver    *outputReceiver
	registering atomic.Bool
	reportMu    sync.Mutex
}

func (sender *outputSourceSender) WriteRTP(packet *buffer.ExtPacket, layer int32) int32 {
	return sender.Output.writeRTP(packet, layer, sender.receiver)
}

func (sender *outputSourceSender) Close() {
	sender.withReceiver(sender.Output.Close)
}

func (sender *outputSourceSender) withReceiver(fn func()) {
	// AddDownTrack invokes initial metadata synchronously inside SetReceiver,
	// which already holds writeMu. Later source events take the normal lock.
	if !sender.registering.Load() {
		sender.Output.writeMu.Lock()
		defer sender.Output.writeMu.Unlock()
	}
	if sender.Output.Receiver() == sender.receiver {
		fn()
	}
}

func (sender *outputSourceSender) ReceiverRestart(receiver sfu.TrackReceiver) {
	sender.withReceiver(func() { sender.Output.receiverRestartLocked(receiver) })
}

func (sender *outputSourceSender) UpTrackLayersChange() {
	sender.withReceiver(sender.Output.UpTrackLayersChange)
}

func (sender *outputSourceSender) UpTrackBitrateAvailabilityChange() {
	sender.withReceiver(sender.Output.UpTrackBitrateAvailabilityChange)
}

func (sender *outputSourceSender) UpTrackMaxPublishedLayerChange(layer int32) {
	sender.withReceiver(func() { sender.Output.UpTrackMaxPublishedLayerChange(layer) })
}

func (sender *outputSourceSender) UpTrackMaxTemporalLayerSeenChange(layer int32) {
	sender.withReceiver(func() { sender.Output.UpTrackMaxTemporalLayerSeenChange(layer) })
}

func (sender *outputSourceSender) UpTrackBitrateReport(layers []int32, rates sfu.Bitrates) {
	sender.withReceiver(func() { sender.Output.UpTrackBitrateReport(layers, rates) })
}

func (sender *outputSourceSender) HandleRTCPSenderReportData(payloadType webrtc.PayloadType, layer int32, _ *livekit.RTCPSenderReportState) error {
	// Registration already owns writeMu. Serialize bootstrap callbacks and
	// read accepted state so a queued older snapshot cannot replace a live SR.
	apply := func() error {
		if sender.Output.Receiver() != sender.receiver {
			return nil
		}
		current := sender.receiver.currentSenderReport(layer)
		if current == nil {
			return nil
		}
		return sender.Output.HandleRTCPSenderReportData(payloadType, layer, current)
	}
	sender.reportMu.Lock()
	if sender.registering.Load() {
		defer sender.reportMu.Unlock()
		return apply()
	}
	sender.reportMu.Unlock()
	sender.Output.writeMu.Lock()
	defer sender.Output.writeMu.Unlock()
	return apply()
}

func (output *Output) replaceReceiver(receiver *outputReceiver) error {
	output.writeMu.Lock()
	defer output.writeMu.Unlock()
	if output.IsClosed() {
		return io.ErrClosedPipe
	}
	// A different source has different RTP/NTP references even with the same
	// logical layer SSRCs. Restart clears those references; Resync does not.
	output.DownTrack.ReceiverRestart(output.Receiver())
	output.DownTrack.SetReceiver(receiver)
	output.mu.Lock()
	output.current = -1
	output.hasAllocation = false
	output.capReductionRaw = 0
	output.reconcileLocked(false)
	output.mu.Unlock()
	return nil
}

// BeginFrame fences a controlled Native input before any of its outputs arrive.
// Raw RTP has no such boundary and keeps DownTrack's ordinary switching path.
func (output *Output) BeginFrame() {
	output.writeMu.Lock()
	defer output.writeMu.Unlock()
	output.mu.Lock()
	switching := !output.closed && output.hasAllocation && output.current >= 0 &&
		output.allocation.TargetLayer.IsValid() && output.current != output.allocation.TargetLayer.Spatial
	output.mu.Unlock()
	if !switching {
		return
	}
	output.DownTrack.Resync()
	output.mu.Lock()
	output.current = -1
	output.mu.Unlock()
}

func (output *Output) Resync() {
	output.writeMu.Lock()
	defer output.writeMu.Unlock()
	output.DownTrack.Resync()
	output.mu.Lock()
	output.current = -1
	output.hasAllocation = false
	output.capReductionRaw = 0
	output.mu.Unlock()
}

func (output *Output) ReceiverRestart(receiver sfu.TrackReceiver) {
	output.writeMu.Lock()
	defer output.writeMu.Unlock()
	output.receiverRestartLocked(receiver)
}

func (output *Output) receiverRestartLocked(receiver sfu.TrackReceiver) {
	output.DownTrack.ReceiverRestart(receiver)
	output.mu.Lock()
	output.current = -1
	output.capReductionRaw = 0
	// ReceiverBase updates availability after forwarding a new input. Arm the
	// library's existing acquisition target before that first recovery AU arrives.
	if !output.closed && output.rawTarget > 0 {
		output.allocation = output.AllocateOptimal(false, false)
		output.hasAllocation = true
	}
	output.mu.Unlock()
}

func (output *Output) SetMaxSpatialLayer(layer int32) {
	output.DownTrack.SetMaxSpatialLayer(layer)
	output.Reconcile()
}

func (output *Output) SetMaxTemporalLayer(layer int32) {
	output.DownTrack.SetMaxTemporalLayer(layer)
	output.Reconcile()
}

func (output *Output) UpTrackLayersChange() {
	output.DownTrack.UpTrackLayersChange()
	output.Reconcile()
}

func (output *Output) UpTrackBitrateAvailabilityChange() {
	output.DownTrack.UpTrackBitrateAvailabilityChange()
	output.Reconcile()
}

func (output *Output) UpTrackMaxPublishedLayerChange(layer int32) {
	output.DownTrack.UpTrackMaxPublishedLayerChange(layer)
	output.Reconcile()
}

func (output *Output) UpTrackMaxTemporalLayerSeenChange(layer int32) {
	output.DownTrack.UpTrackMaxTemporalLayerSeenChange(layer)
	output.Reconcile()
}

func (output *Output) UpTrackBitrateReport(layers []int32, rates sfu.Bitrates) {
	output.DownTrack.UpTrackBitrateReport(layers, rates)
	output.Reconcile()
}

func (output *Output) Close() {
	output.mu.Lock()
	output.closed = true
	output.mu.Unlock()
	output.DownTrack.Close()
	output.notifyDemand()
}

func (output *Output) notifyDemand() {
	if output.onDemandChanged != nil {
		output.onDemandChanged()
	}
}
