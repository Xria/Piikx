package forwarding

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/diagnostics"
	"github.com/TNTcraftHIM/Piik/internal/thirdparty/livekit/sendsidebwe"
	"github.com/livekit/livekit-server/pkg/sfu"
	"github.com/livekit/livekit-server/pkg/sfu/buffer"
	"github.com/livekit/livekit-server/pkg/sfu/bwe"
	"github.com/livekit/livekit-server/pkg/sfu/ccutils"
	"github.com/livekit/livekit-server/pkg/sfu/streamallocator"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils/mono"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

type TransportOptions struct {
	Source         *Source
	Settings       webrtc.SettingEngine
	ConnectionID   string
	InitialBitrate int
	MaxBitrateCap  int64 // Video cap in bps. Zero is unlimited.
	Audio          webrtc.TrackLocal
	// OnDemandChanged must only signal its owner without blocking or reentering
	// Transport. Callers can coalesce signals in their existing bounded owner.
	OnDemandChanged func()
}

// Transport is outgoing-only. Its caller owns signaling, ICE events and the
// shared UDP mux. Video RTCP is callback-driven; never read VideoSender's RTCP.
type Transport struct {
	PC           *webrtc.PeerConnection
	Output       *Output
	VideoSender  *webrtc.RTPSender
	AudioSender  *webrtc.RTPSender
	source       *Source
	estimator    *sendsidebwe.SendSideBWE
	prober       *ccutils.Prober
	probe        ccutils.ProbeClusterInfo
	rawTarget    atomic.Int64
	cap          atomic.Int64
	pacer        *boundedPacer
	observed     atomic.Bool
	mu           sync.Mutex
	attached     bool
	suspended    bool
	closed       bool
	paddingReady bool
	closeOnce    sync.Once
	closeErr     error
	readers      sync.WaitGroup
}

func NewTransport(options TransportOptions) (_ *Transport, err error) {
	if options.Source == nil || options.ConnectionID == "" || options.InitialBitrate <= 0 {
		return nil, errors.New("forwarding transport options are invalid")
	}
	transport := &Transport{source: options.Source}
	transport.rawTarget.Store(int64(options.InitialBitrate))
	transport.cap.Store(max(options.MaxBitrateCap, 0))
	defer func() {
		if err != nil {
			_ = transport.Close()
		}
	}()
	codec := options.Source.Codec()
	media := &webrtc.MediaEngine{}
	if err = registerVideoCodec(media, codec); err != nil {
		return nil, err
	}
	if options.Audio != nil {
		audio, ok := options.Audio.(interface {
			Codec() webrtc.RTPCodecCapability
		})
		if !ok {
			return nil, errors.New("forwarding audio codec is unavailable")
		}
		if err = media.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: audio.Codec(), PayloadType: 111,
		}, webrtc.RTPCodecTypeAudio); err != nil {
			return nil, err
		}
	}
	factory := buffer.NewFactoryOfBufferFactory(options.Source.maxPackets, buffer.InitPacketBufferSizeAudio).CreateBufferFactory()
	settings := options.Settings
	if slog.Default().Enabled(context.Background(), slog.LevelDebug) {
		settings.LoggerFactory = diagnostics.PionLoggerFactory("connectionId", diagnostics.ID(options.ConnectionID))
	}
	settings.BufferFactory = packetBufferFactory(factory)
	registry := &interceptor.Registry{}
	// LiveKit records actual paced sends and owns this extension's sequence space.
	if err = media.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{
		URI: "http://www.ietf.org/id/draft-holmer-rmcat-transport-wide-cc-extensions-01",
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}
	// DownTrack owns video retransmission; registering default NACK interceptors
	// here would create a second responder. Pion schedules reports, while the
	// DownTrack supplies its projected video clock and matching RTT state.
	if err = configureRTCPReports(registry, func(ssrc uint32) *sfu.DownTrack {
		if transport.Output.SSRC() == ssrc {
			return transport.Output.DownTrack
		}
		return nil
	}); err != nil {
		return nil, err
	}
	registry.Add(&connectedRTP{connected: func() bool {
		return transport.PC.ConnectionState() == webrtc.PeerConnectionStateConnected
	}})
	transport.PC, err = webrtc.NewAPI(webrtc.WithMediaEngine(media),
		webrtc.WithInterceptorRegistry(registry), webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, err
	}
	log := diagnostics.MediaLogger("transport").WithValues("connectionId", diagnostics.ID(options.ConnectionID))
	log.Debugw("transport-created", "rtcPeerId", diagnostics.ID(transport.PC.ID()), "codec", codec.MimeType,
		"initialBitrate", options.InitialBitrate, "packetCapacity", options.Source.maxPackets)
	transport.estimator = sendsidebwe.NewSendSideBWE(sendsidebwe.SendSideBWEParams{
		Config: sendsidebwe.DefaultSendSideBWEConfig, Logger: log,
	})
	transport.estimator.SetBWEListener(transport)
	transport.prober = ccutils.NewProber(ccutils.ProberParams{Listener: transport, Logger: log})
	transport.pacer = newPacedQueue(log, options.Source.maxPackets, transport.rawTarget.Load(), transport.cap.Load(), transport.estimator)
	transport.pacer.SetPacerProbeObserverListener(transport)
	track, err := sfu.NewDownTrack(sfu.DownTrackParams{
		Codecs: []webrtc.RTPCodecParameters{codec}, Source: livekit.TrackSource_SCREEN_SHARE,
		Receiver: &outputReceiver{Source: options.Source}, BufferFactory: factory, SubID: livekit.ParticipantID(options.ConnectionID),
		StreamID: options.Source.StreamID(), MaxTrack: options.Source.maxPackets,
		Pacer: transport.pacer, Logger: log, Listener: transport,
		RTCPWriter: transport.PC.WriteRTCP, DisableSenderReportPassThrough: true,
		EnableStartAtDesiredQuality: true,
	})
	if err != nil {
		return nil, err
	}
	transport.Output = NewOutput(track, int64(options.InitialBitrate))
	transport.Output.cap = transport.cap.Load()
	transport.Output.feedbackObserved = transport.observed.Load
	transport.Output.congestionState = transport.estimator.CongestionState
	track.Receiver().(*outputReceiver).output = transport.Output
	transport.Output.onActivity = transport.mediaActivity
	transport.Output.onDemandChanged = options.OnDemandChanged
	track.SetStreamAllocatorListener(transport)
	track.AddReceiverReportListener(func(*sfu.DownTrack, *rtcp.ReceiverReport) {
		transport.mu.Lock()
		defer transport.mu.Unlock()
		if !transport.closed {
			transport.paddingReady = true
			transport.driveProbeLocked()
		}
	})
	transport.Output.SetMaxSpatialLayer(int32(len(options.Source.TrackInfo().Layers) - 1))
	transceiver, err := transport.PC.AddTransceiverFromTrack(track,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	if err != nil {
		return nil, err
	}
	track.SetTransceiver(transceiver)
	transport.VideoSender = transceiver.Sender()
	if options.Audio != nil {
		transport.AudioSender, err = transport.PC.AddTrack(options.Audio)
		if err != nil {
			return nil, err
		}
		transport.readers.Add(1)
		go func() {
			defer transport.readers.Done()
			for {
				if _, _, readErr := transport.AudioSender.ReadRTCP(); readErr != nil {
					return
				}
			}
		}()
	}
	return transport, nil
}

func (transport *Transport) SetConnected() error {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	return transport.attachLocked()
}

// SyncConnectionState reads the live state under the transport lock since Pion
// delivers PeerConnection callbacks asynchronously.
func (transport *Transport) SyncConnectionState() error {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if transport.PC.ConnectionState() == webrtc.PeerConnectionStateConnected {
		if err := transport.attachLocked(); err != nil {
			return err
		}
		if transport.suspended {
			transport.suspended = false
			transport.Output.Resync()
			transport.refreshBudgetLocked()
		}
	} else if !transport.closed && transport.attached && !transport.suspended {
		transport.suspended = true
		transport.Output.SetBudget(0)
		transport.driveProbeLocked()
	}
	return nil
}

func (transport *Transport) attachLocked() error {
	if transport.closed {
		return io.ErrClosedPipe
	}
	if transport.attached {
		return nil
	}
	receiver := transport.Output.Receiver().(*outputReceiver)
	receiver.attached = true
	if err := receiver.AddDownTrack(transport.Output); err != nil {
		receiver.attached = false
		return err
	}
	transport.attached = true
	transport.Output.SetConnected()
	transport.Output.Reconcile()
	return nil
}

func (transport *Transport) CurrentSource() *Source {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	return transport.source
}

// ReplaceSource retains the connection and its congestion state. The caller
// prepares recovery in next and serializes group lifetime with this handoff.
func (transport *Transport) ReplaceSource(next *Source) error {
	recovery := false
	// Register first so feedback runs after every lock below has been released.
	defer func() {
		if recovery {
			for layer := range next.TrackInfo().Layers {
				next.SendPLI(int32(layer), true)
			}
		}
	}()
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if transport.closed || transport.Output.IsClosed() {
		return io.ErrClosedPipe
	}
	if next == nil {
		return errors.New("replacement video source is absent")
	}
	next.mu.Lock()
	defer next.mu.Unlock()
	if err := validateReplacement(transport.source, next); err != nil {
		return err
	}
	if next == transport.source {
		return nil
	}
	receiver := &outputReceiver{Source: next, output: transport.Output, attached: transport.attached}
	if err := transport.Output.replaceReceiver(receiver); err != nil {
		return err
	}
	transport.source = next
	recovery = transport.attached
	return nil
}

// next.mu prevents source closure between validation and receiver attachment.
func validateReplacement(current, next *Source) error {
	if next.closed || next.IsClosed() {
		return io.ErrClosedPipe
	}
	before, after := current.Codec(), next.Codec()
	if before.PayloadType != after.PayloadType || before.MimeType != after.MimeType ||
		before.ClockRate != after.ClockRate || before.Channels != after.Channels ||
		before.SDPFmtpLine != after.SDPFmtpLine || !slices.Equal(before.RTCPFeedback, after.RTCPFeedback) ||
		current.TrackID() != next.TrackID() || current.StreamID() != next.StreamID() ||
		current.VideoLayerMode() != next.VideoLayerMode() || current.maxPackets != next.maxPackets ||
		len(current.TrackInfo().Layers) != len(next.TrackInfo().Layers) ||
		!slices.Equal(current.HeaderExtensions(), next.HeaderExtensions()) {
		return errors.New("replacement video source changed its transport contract")
	}
	return nil
}

// TargetBitrate reports the raw estimate and feedback status for TWCC-tracked video.
func (transport *Transport) TargetBitrate() (int, bool) {
	return int(transport.rawTarget.Load()), transport.observed.Load()
}

// SetCap sets the video ceiling in bps. Zero clears it. Update the source's
// layer ceilings first so a reduction can retain the current spatial layer.
func (transport *Transport) SetCap(cap int64) {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	cap = max(cap, 0)
	if transport.closed || transport.cap.Load() == cap {
		return
	}
	transport.cap.Store(cap)
	if cap > 0 && (transport.rawTarget.Load() >= cap || int64(transport.probe.Goal.DesiredBps) > cap) {
		transport.stopProbeLocked()
	}
	transport.pacer.setCap(transport.rawTarget.Load(), cap)
	transport.Output.setCap(cap)
}

func (transport *Transport) BandwidthLimited() bool {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	return transport.Output.BandwidthLimited() || (transport.probe.Id == ccutils.ProbeClusterIdInvalid &&
		transport.estimator.CongestionState() == bwe.CongestionStateCongested)
}

func (transport *Transport) RequiredActiveCount() int {
	state := transport.Output.State()
	highest := state.Target
	if !state.Paused {
		highest = max(highest, state.Current)
	}
	if transport.observed.Load() {
		highest = max(highest, state.Prepare)
	}
	if highest < 0 && !state.Paused {
		highest = transport.Output.MaxLayer().Spatial
	}
	return int(highest + 1)
}

// Egress counts successful RTP writes, including headers but excluding SRTP/UDP
// overhead. It is local delivery to Pion, not proof of remote receipt or decode.
func (transport *Transport) Egress() EgressStats {
	return transport.pacer.stats()
}

func (transport *Transport) refreshBudgetLocked() {
	if transport.probe.Id == ccutils.ProbeClusterIdInvalid || transport.probe.Result.EndTime != 0 {
		transport.pacer.SetBitrate(int(transport.rawTarget.Load()))
	}
	if !transport.suspended {
		transport.Output.SetBudget(transport.rawTarget.Load())
	}
}

func (transport *Transport) Close() error {
	transport.closeOnce.Do(func() {
		transport.mu.Lock()
		transport.closed = true
		attached := transport.attached
		transport.stopProbeLocked()
		transport.mu.Unlock()
		if transport.PC != nil {
			transport.closeErr = transport.PC.Close()
		}
		if transport.Output != nil {
			if attached {
				transport.source.DeleteDownTrack(transport.Output.SubscriberID())
			}
			transport.Output.Close()
		}
		if transport.pacer != nil {
			transport.pacer.Stop()
		}
		transport.readers.Wait()
	})
	return transport.closeErr
}

// LiveKit delivers feedback without a ReadRTCP loop on its callback reader.
func (transport *Transport) OnTransportCCFeedback(_ *sfu.DownTrack, packet *rtcp.TransportLayerCC) {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if !transport.closed {
		transport.estimator.HandleTWCCFeedback(packet)
		transport.observed.Store(true)
		transport.refreshBudgetLocked()
		transport.driveProbeLocked()
	}
}

// HandleTWCCFeedback invokes this synchronously under the transport's event
// lock. Like LiveKit's allocator, retain committed capacity while a recovery
// probe is sending or settling; its congestion ends exploration in driveProbeLocked.
// Outside that probe, congestion can reduce capacity; only a valid completed
// probe can increase it. Warning/clear transitions are not capacity measurements.
func (transport *Transport) OnCongestionStateChange(_, state bwe.CongestionState, capacity int64) {
	if transport.probe.Id == ccutils.ProbeClusterIdInvalid &&
		state == bwe.CongestionStateCongested && capacity > 0 && capacity < transport.rawTarget.Load() {
		transport.rawTarget.Store(capacity)
	}
}

func (*Transport) OnREMB(*sfu.DownTrack, *rtcp.ReceiverEstimatedMaximumBitrate) {}
func (*Transport) OnAvailableLayersChanged(*sfu.DownTrack)                      {}
func (*Transport) OnBitrateAvailabilityChanged(*sfu.DownTrack)                  {}
func (*Transport) OnMaxPublishedSpatialChanged(*sfu.DownTrack)                  {}
func (*Transport) OnMaxPublishedTemporalChanged(*sfu.DownTrack)                 {}
func (*Transport) OnSubscribedLayerChanged(*sfu.DownTrack, buffer.VideoLayer)   {}
func (*Transport) OnResume(*sfu.DownTrack)                                      {}
func (*Transport) IsBWEEnabled(*sfu.DownTrack) bool                             { return true }
func (*Transport) BWEType() bwe.BWEType                                         { return bwe.BWETypeSendSide }
func (*Transport) IsSubscribeMutable(*sfu.DownTrack) bool                       { return true }
func (transport *Transport) OnSubscriptionChanged(*sfu.DownTrack)               { transport.Output.Reconcile() }
func (*Transport) OnBindAndConnected()                                          {}
func (transport *Transport) OnStatsUpdate(stats *livekit.AnalyticsStat) {
	if slog.Default().Enabled(context.Background(), slog.LevelDebug) {
		raw, cap := transport.rawTarget.Load(), transport.cap.Load()
		slog.Debug("media-stats", "scope", "forwarding", "rtcPeerId", diagnostics.ID(transport.PC.ID()),
			"rtp", stats, "egress", transport.Egress(), "targetBitrate", cappedBitrate(raw, cap),
			"rawTargetBitrate", raw, "effectiveBitrateCap", cap,
			"pendingPackets", transport.pacer.pendingCount(), "packetCapacity", transport.pacer.limit)
	}
}
func (*Transport) OnMaxSubscribedLayerChanged(int32) {}
func (transport *Transport) OnRttUpdate(rtt uint32) {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if !transport.closed {
		transport.estimator.UpdateRTT(float64(rtt) / 1000)
	}
}
func (*Transport) OnCodecNegotiated(webrtc.RTPCodecCapability) {}
func (*Transport) OnDownTrackClose(bool)                       {}
func (*Transport) OnStreamStarted(time.Duration)               {}

// Probe orchestration below adapts the single-track flow from LiveKit v1.13.6:
// https://github.com/livekit/livekit/blob/v1.13.6/pkg/sfu/streamallocator/streamallocator.go
// Copyright 2023 LiveKit, Inc.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software distributed
// under the License is distributed on an "AS IS" BASIS, WITHOUT WARRANTIES OR
// CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

func (transport *Transport) mediaActivity() {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	transport.driveProbeLocked()
}

func (transport *Transport) driveProbeLocked() {
	if transport.closed || !transport.attached || transport.suspended || transport.PC.ConnectionState() != webrtc.PeerConnectionStateConnected {
		transport.paddingReady = false
		transport.stopProbeLocked()
		return
	}
	if transport.probe.Id != ccutils.ProbeClusterIdInvalid {
		demand, _ := transport.Output.probeDemand()
		if transport.probe.Result.EndTime == 0 && (!transport.paddingReady || demand <= 0 ||
			transport.estimator.CongestionState() != bwe.CongestionStateNone || transport.estimator.ProbeClusterIsGoalReached() ||
			mono.Now().Sub(transport.probe.CreatedAt) >= transport.probe.Goal.Duration) {
			transport.stopProbeLocked()
		}
		if transport.probe.Result.EndTime != 0 {
			if signal, capacity, finalized := transport.estimator.ProbeClusterFinalize(); finalized {
				if signal == ccutils.ProbeSignalNotCongesting && capacity > transport.rawTarget.Load() {
					transport.rawTarget.Store(capacity)
				}
				transport.probe = ccutils.ProbeClusterInfoInvalid
				transport.refreshBudgetLocked()
			}
		}
	}
	config := streamallocator.DefaultStreamAllocatorConfig
	if transport.Output.State().Paused && transport.estimator.CongestionState() != bwe.CongestionStateNone &&
		transport.pacer.TimeSinceLastSentPacket() > config.PausedMinWait {
		transport.stopProbeLocked()
		transport.estimator.Reset()
		transport.probe = ccutils.ProbeClusterInfoInvalid
	}
	if transport.probe.Id != ccutils.ProbeClusterIdInvalid || !transport.paddingReady ||
		!transport.observed.Load() || !transport.estimator.CanProbe() {
		return
	}
	delta, usage := transport.Output.probeDemand()
	if delta <= 0 {
		return
	}
	goal := ccutils.ProbeClusterGoal{AvailableBandwidthBps: int(transport.rawTarget.Load()),
		ExpectedUsageBps: int(usage), DesiredBps: int(usage + max(delta*config.ProbeOveragePct/100, config.ProbeMinBps)),
		Duration: transport.estimator.ProbeDuration()}
	transport.probe = transport.prober.AddCluster(ccutils.ProbeClusterModeUniform, cappedProbeGoal(goal, transport.cap.Load()))
	transport.estimator.ProbeClusterStarting(transport.probe)
	transport.pacer.StartProbeCluster(transport.probe)
	transport.Output.SetProbeClusterId(transport.probe.Id)
}

func (transport *Transport) stopProbeLocked() {
	if transport.probe.Id == ccutils.ProbeClusterIdInvalid || transport.probe.Result.EndTime != 0 {
		return
	}
	transport.probe = transport.pacer.EndProbeCluster(transport.probe.Id)
	transport.Output.SwapProbeClusterId(transport.probe.Id, ccutils.ProbeClusterIdInvalid)
	transport.estimator.ProbeClusterDone(transport.probe)
	transport.prober.Reset(transport.probe)
	transport.pacer.cancelProbes(transport.probe.Id)
}

// AddCluster returns the exact cluster synchronously. Initializing it there
// avoids reentering the Prober while its own cluster-start mutex is held.
func (*Transport) OnProbeClusterSwitch(ccutils.ProbeClusterInfo) {}

func (transport *Transport) OnSendProbe(bytesToSend int) {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	transport.driveProbeLocked()
	if transport.probe.Id == ccutils.ProbeClusterIdInvalid || transport.probe.Result.EndTime != 0 {
		return
	}
	written := transport.Output.WriteProbePackets(bytesToSend, true)
	transport.prober.ProbesSent(written)
	// Zero can be a temporary non-frame-boundary. The library-supplied cluster
	// duration bounds retries; only connection/RR authority controls readiness.
}

func (transport *Transport) OnPacerProbeObserverClusterComplete(id ccutils.ProbeClusterId) {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if transport.probe.Id == id {
		transport.stopProbeLocked()
	}
}

// The SRTP write boundary also covers queued video, retransmissions and the
// shared audio track's binding, all of which can outlive the state callback.
type connectedRTP struct {
	interceptor.NoOp
	connected func() bool
}

func (gate *connectedRTP) NewInterceptor(string) (interceptor.Interceptor, error) {
	return gate, nil
}

func (gate *connectedRTP) BindLocalStream(_ *interceptor.StreamInfo, writer interceptor.RTPWriter) interceptor.RTPWriter {
	return interceptor.RTPWriterFunc(func(header *rtp.Header, payload []byte, attributes interceptor.Attributes) (int, error) {
		if !gate.connected() {
			return 0, nil
		}
		return writer.Write(header, payload, attributes)
	})
}
