package nativehost

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/app/mediaedge"
	"github.com/TNTcraftHIM/Piik/internal/app/nativeagora"
	"github.com/TNTcraftHIM/Piik/internal/diagnostics"
	"github.com/TNTcraftHIM/Piik/internal/media/encoded"
)

// Agora starts an audience only at an IDR but does not reliably ask the helper
// for one when an audience subscribes, while the native encoder emits one every
// 60 s (2026-12-09 local repro). Keep an IDR within reach of every subscriber.
var agoraKeyframeInterval = 2 * time.Second

type AgoraPublicationConfig struct {
	AppID, Channel, Token, EncryptionSecret, EncryptionSalt string
	UID, MaxBitrate                                         uint32
	Paused                                                  bool
	MaxVideoBitratePerEdge                                  *uint32
}

type AgoraStatsSample struct {
	SampleTimestampMs  int64   `json:"sampleTimestampMs"`
	SampleWindowMs     int64   `json:"sampleWindowMs"`
	RequestedBitrate   uint32  `json:"requestedBitrate"`
	TargetSendBitrate  uint32  `json:"targetSendBitrate"`
	SendBitrate        float64 `json:"sendBitrate"`
	AudioSendBitrate   float64 `json:"audioSendBitrate"`
	PushedBitrate      float64 `json:"pushedBitrate"`
	SendFrameRate      float64 `json:"sendFrameRate"`
	PushedVideoFrames  uint64  `json:"pushedVideoFrames"`
	PushVideoFailures  uint64  `json:"pushVideoFailures"`
	SkippedDeltaFrames uint64  `json:"skippedDeltaFrames"`
	DroppedVideoFrames uint64  `json:"droppedVideoFrames"`
	PushedAudioFrames  uint64  `json:"pushedAudioFrames"`
	PushAudioFailures  uint64  `json:"pushAudioFailures"`
	DroppedAudioFrames uint64  `json:"droppedAudioFrames"`
	TxPacketLossRate   int     `json:"txPacketLossRate"`
	RttMs              int     `json:"rttMs"`
	IntraRequests      uint64  `json:"intraRequests"`
	IntraForwarded     uint64  `json:"intraForwarded"`
	Width              uint32  `json:"width"`
	Height             uint32  `json:"height"`
	Audio              bool    `json:"audio"`
	AudioBitrate       uint32  `json:"audioBitrate"`
	H264Profile        string  `json:"h264Profile"`
	Published          bool    `json:"published"`
	Paused             bool    `json:"paused"`
}

type agoraPublication struct {
	session       *Session
	key           publicationKey
	start         time.Time
	cancel        context.CancelFunc
	prepareDone   chan struct{}
	closing       chan struct{}
	closeOnce     sync.Once
	consumer      *mediaedge.AgoraConsumer
	unregisterPCM func()

	// Admission and event authority belong to session.mu.
	failed     bool
	earlyState nativeagora.StateEvent

	mu                sync.Mutex
	proc              nativeagora.Session
	paused, published bool
}

func (session *Session) PrepareAgoraPublication(ctx context.Context, generation, connectionID string, cfg AgoraPublicationConfig) (mediaedge.PublicationMedia, error) {
	prepare, err := session.BeginAgoraPublication(ctx, generation, connectionID, cfg)
	if err != nil {
		return mediaedge.PublicationMedia{}, err
	}
	return prepare()
}

// BeginAgoraPublication reserves the request before the control reader can
// receive its close. The returned operation performs the blocking join.
func (session *Session) BeginAgoraPublication(ctx context.Context, generation, connectionID string, cfg AgoraPublicationConfig) (func() (mediaedge.PublicationMedia, error), error) {
	key := publicationKey{generation: generation, connectionID: connectionID}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed || session.ctx.Err() != nil || session.source == nil || session.source.Codec() != "h264" ||
		(session.agoraProcess == "" && session.agoraLauncher == nil) ||
		session.agoras[key] != nil || session.agoraPending[key] != nil || len(session.agoras)+len(session.agoraPending) >= 2 {
		return nil, errors.New("native Agora publication is unavailable")
	}
	if cfg.MaxVideoBitratePerEdge != nil {
		if err := session.setUploadLimitLocked(*cfg.MaxVideoBitratePerEdge); err != nil {
			return nil, err
		}
	}
	joinCtx, cancel := context.WithCancel(ctx)
	stopCancel := context.AfterFunc(session.ctx, cancel)
	p := &agoraPublication{session: session, key: key, start: time.Now(), cancel: cancel, prepareDone: make(chan struct{}),
		closing: make(chan struct{}), paused: cfg.Paused, published: true}
	if session.agoraPending == nil {
		session.agoraPending = make(map[publicationKey]*agoraPublication)
	}
	session.agoraPending[key] = p
	source, audio, fps := session.source, session.audioSource, session.captureFPS
	return func() (mediaedge.PublicationMedia, error) {
		installed := false
		defer func() {
			stopCancel()
			cancel()
			if !installed {
				p.close()
				session.mu.Lock()
				delete(session.agoraPending, key)
				session.mu.Unlock()
			}
			close(p.prepareDone)
		}()
		if err := joinCtx.Err(); err != nil {
			return mediaedge.PublicationMedia{}, err
		}
		consumer, media, err := source.AttachAgora(audio, cfg.MaxBitrate, mediaedge.AgoraCallbacks{
			OnVideo: p.sendVideo,
			OnExceedsCeiling: func(_, _ uint32) {
				p.fail(nativeagora.StateEvent{State: "failed", Stage: "picture-too-large"})
			},
			OnUnavailable: func() {
				p.fail(nativeagora.StateEvent{State: "failed", Stage: "output-unavailable"})
			},
		})
		if err != nil {
			return mediaedge.PublicationMedia{}, err
		}
		p.consumer = consumer
		if audio != nil {
			p.unregisterPCM = audio.RegisterPCMConsumer(p.sendAudio)
		}
		config := nativeagora.StartConfig{
			AppID: cfg.AppID, Channel: cfg.Channel, UID: cfg.UID, Token: cfg.Token,
			EncryptionSecret: cfg.EncryptionSecret, EncryptionSalt: cfg.EncryptionSalt,
			TargetBitrateKbps: nativeagora.ClampTargetBitrateKbps(int(media.Layers[0].Bitrate / 1000)),
			Width:             media.Layers[0].Width, Height: media.Layers[0].Height, FPS: fps,
			Audio: audio != nil, AudioBitrate: media.AudioBitrate, Paused: cfg.Paused,
		}
		launcher := session.agoraLauncher
		if launcher == nil {
			launcher = launchAgora
		}
		proc, err := launcher(joinCtx, session.agoraProcess, config, p.handlers())
		p.mu.Lock()
		p.proc = proc
		p.mu.Unlock()
		if err != nil || proc == nil {
			return mediaedge.PublicationMedia{}, errors.New("Agora helper could not join")
		}

		session.mu.Lock()
		if session.closed || session.ctx.Err() != nil || joinCtx.Err() != nil || p.failed {
			session.mu.Unlock()
			return mediaedge.PublicationMedia{}, errors.New("native Agora publication was canceled")
		}
		if session.agoras == nil {
			session.agoras = make(map[publicationKey]*agoraPublication)
		}
		delete(session.agoraPending, key)
		session.agoras[key] = p
		installed = true
		consumer.SetActive(!cfg.Paused)
		early := p.earlyState
		session.mu.Unlock()
		if !cfg.Paused {
			consumer.RequestKeyFrame()
		}
		go p.repeatKeyframes(agoraKeyframeInterval)
		if early.State != "" {
			p.onState(early)
		}
		return consumer.Media(), nil
	}, nil
}

func launchAgora(ctx context.Context, path string, config nativeagora.StartConfig, handlers nativeagora.Handlers) (nativeagora.Session, error) {
	proc, err := nativeagora.StartProcess(ctx, path, config, handlers)
	if err != nil {
		return nil, err
	}
	return proc, nil
}

// Both streams share this clock because the SDK aligns audio and video by their timestamps.
func (p *agoraPublication) timestampMs() int64 {
	return p.start.UnixMilli() + time.Since(p.start).Milliseconds()
}

func (p *agoraPublication) sendVideo(frame encoded.Frame, width, height uint32) {
	p.session.mu.Lock()
	fps := p.session.captureFPS
	p.session.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.proc != nil && !p.paused && p.published {
		p.proc.SendVideo(frame.Data, frame.Recovery, p.timestampMs(), width, height, fps)
	}
}

func (p *agoraPublication) sendAudio(pcm []byte, _ time.Duration) {
	if !p.current() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.proc != nil && !p.paused && p.published {
		p.proc.SendAudio(pcm, p.timestampMs())
	}
}

func (p *agoraPublication) logger() *slog.Logger {
	return slog.Default().With("share", diagnostics.ID(p.session.shareID), "connection", diagnostics.ID(p.key.connectionID),
		"publication", diagnostics.ID(p.key.generation))
}

func (p *agoraPublication) handlers() nativeagora.Handlers {
	log := p.logger()
	return nativeagora.Handlers{
		OnState: p.onState,
		OnUplinkTarget: func(bps uint32) {
			p.consumer.SetTargetBitrate(bps)
			log.Debug("agora-publication", "event", "uplink-target", "targetBitrateBps", bps)
		},
		OnIntraRequest: func(raw uint64) {
			p.consumer.RequestKeyFrame()
			log.Debug("agora-publication", "event", "intra-request", "rawCount", raw)
		},
		OnKeyframeNeeded: p.consumer.RequestKeyFrame,
		OnTokenWillExpire: func() {
			if p.current() {
				p.emit(Event{Type: "agora-publication-token-expiring", Current: p.current})
			}
		},
		OnError: func(err nativeagora.ErrorEvent) {
			log.Debug("agora-publication", "event", "helper-error", "stage", err.Stage, "code", err.Code)
		},
		OnDiagnostic: func(event nativeagora.DiagnosticEvent) {
			log.Debug("agora-publication", "event", "helper-diagnostic", "diagnostic", event)
		},
		OnStats: p.onStats,
	}
}

func (p *agoraPublication) current() bool {
	session := p.session
	session.mu.Lock()
	defer session.mu.Unlock()
	return !session.closed && session.agoras[p.key] == p
}

func (p *agoraPublication) onState(state nativeagora.StateEvent) {
	switch state.State {
	case "failed":
		p.fail(state)
	case "connected", "reconnecting", "disconnected":
		session := p.session
		session.mu.Lock()
		if session.agoraPending[p.key] == p && !p.failed {
			p.earlyState = state
		}
		current := !session.closed && session.agoras[p.key] == p
		session.mu.Unlock()
		if current {
			p.emitState(state, p.current)
		}
	}
}

func (p *agoraPublication) fail(state nativeagora.StateEvent) {
	session := p.session
	session.mu.Lock()
	active := session.agoras[p.key] == p
	if session.closed || p.failed || (!active && session.agoraPending[p.key] != p) {
		session.mu.Unlock()
		return
	}
	p.failed = true
	if active {
		delete(session.agoras, p.key)
	}
	p.cancel()
	session.mu.Unlock()
	if !active {
		return
	}
	go func() {
		p.close()
		p.emitState(state, func() bool {
			session.mu.Lock()
			defer session.mu.Unlock()
			return !session.closed && session.agoras[p.key] == nil && session.agoraPending[p.key] == nil
		})
	}()
}

func (p *agoraPublication) emitState(state nativeagora.StateEvent, current func() bool) {
	p.logger().Debug("agora-publication", "event", "helper-state", "state", state.State,
		"reason", state.Reason, "code", state.ErrorCode, "stage", state.Stage)
	p.emit(Event{Type: "agora-publication-state", Current: current, State: state.State,
		Reason: state.Reason, ErrorCode: state.ErrorCode, Stage: state.Stage})
}

func (p *agoraPublication) onStats(stats nativeagora.StatsEvent, droppedVideo, droppedAudio uint64) {
	if !p.current() {
		return
	}
	p.session.mu.Lock()
	profile := p.session.profileLevelID
	p.session.mu.Unlock()
	media := p.consumer.Media()
	rtt := stats.GatewayRtt
	if rtt <= 0 {
		rtt = stats.LastmileDelay
	}
	sample := AgoraStatsSample{
		SampleTimestampMs: time.Now().UnixMilli(), SampleWindowMs: stats.WindowMs,
		RequestedBitrate: media.Layers[0].Bitrate, TargetSendBitrate: stats.TargetBitrateBps,
		SendBitrate: float64(stats.TxVideoKBitRate) * 1000, AudioSendBitrate: float64(stats.TxAudioKBitRate) * 1000,
		PushedBitrate: stats.PushedVideoKbps * 1000, SendFrameRate: stats.PushedFPS,
		PushedVideoFrames: stats.PushedVideoFrames, PushVideoFailures: stats.PushVideoFailures,
		SkippedDeltaFrames: stats.SkippedDeltaFrames, DroppedVideoFrames: droppedVideo,
		PushedAudioFrames: stats.PushedAudioFrames, PushAudioFailures: stats.PushAudioFailures, DroppedAudioFrames: droppedAudio,
		TxPacketLossRate: stats.TxPacketLossRate, RttMs: rtt, IntraRequests: stats.IntraRequests, IntraForwarded: stats.IntraForwarded,
		Width: stats.Width, Height: stats.Height, Audio: media.Audio, AudioBitrate: media.AudioBitrate,
		H264Profile: profile, Published: stats.Published, Paused: stats.Paused,
	}
	p.logger().Debug("agora-publication", "event", "stats", "targetBitrateBps", sample.TargetSendBitrate,
		"sendBitrateBps", sample.SendBitrate, "fps", sample.SendFrameRate, "rttMs", sample.RttMs,
		"droppedVideo", droppedVideo, "droppedAudio", droppedAudio)
	p.emit(Event{Type: "agora-publication-stats", Current: p.current, AgoraStats: &sample})
}

func (p *agoraPublication) emit(event Event) {
	event.ShareID, event.ConnectionID, event.PublicationGeneration = p.session.shareID, p.key.connectionID, p.key.generation
	p.session.emit(event)
}

func (session *Session) agora(generation, connectionID string) *agoraPublication {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed {
		return nil
	}
	return session.agoras[publicationKey{generation: generation, connectionID: connectionID}]
}

func (session *Session) RenewAgoraToken(generation, connectionID, token string) error {
	p := session.agora(generation, connectionID)
	if p == nil {
		return errors.New("native Agora publication is unavailable")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.proc == nil || p.proc.RenewToken(token) != nil {
		return errors.New("Agora helper could not renew token")
	}
	return nil
}

func (session *Session) UpdateAgoraPublication(generation, connectionID string, maxBitrate *uint32, paused, published *bool) (mediaedge.PublicationMedia, error) {
	p := session.agora(generation, connectionID)
	if p == nil {
		return mediaedge.PublicationMedia{}, errors.New("native Agora publication is unavailable")
	}
	if err := p.update(maxBitrate, paused, published); err != nil {
		return mediaedge.PublicationMedia{}, err
	}
	return p.consumer.Media(), nil
}

func (p *agoraPublication) update(maxBitrate *uint32, paused, published *bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.proc == nil {
		return errors.New("native Agora publication is unavailable")
	}
	nextPaused, nextPublished := p.paused, p.published
	if paused != nil {
		nextPaused = *paused
	}
	if published != nil {
		nextPublished = *published
	}
	if nextPaused != p.paused || nextPublished != p.published {
		if err := p.proc.SetPublishState(nextPaused, nextPublished); err != nil {
			return errors.New("Agora helper could not update publication")
		}
		p.consumer.SetActive(!nextPaused && nextPublished)
		if (!nextPaused && p.paused) || (nextPublished && !p.published) {
			p.consumer.RequestKeyFrame()
		}
		p.paused, p.published = nextPaused, nextPublished
	}
	if maxBitrate != nil {
		// The external encoded sender takes SenderOptions before joining.
		// Live changes reach its input via the shared encoder's output plan.
		p.consumer.SetCeiling(*maxBitrate)
	}
	return nil
}

func (session *Session) CloseAgoraPublication(generation, connectionID string) {
	key := publicationKey{generation: generation, connectionID: connectionID}
	session.mu.Lock()
	if pending := session.agoraPending[key]; pending != nil {
		pending.cancel()
	}
	p := session.agoras[key]
	delete(session.agoras, key)
	session.mu.Unlock()
	if p != nil {
		p.close()
	}
}

func (session *Session) retireAgora() {
	session.mu.Lock()
	active := session.agoras
	session.agoras = nil
	pending := make([]*agoraPublication, 0, len(session.agoraPending))
	for _, p := range session.agoraPending {
		p.cancel()
		pending = append(pending, p)
	}
	session.mu.Unlock()
	for _, p := range active {
		p.close()
	}
	for _, p := range pending {
		<-p.prepareDone
	}
}

// The ticker ends with the publication; paused or withdrawn pictures need none.
func (p *agoraPublication) repeatKeyframes(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.closing:
			return
		case <-p.session.ctx.Done():
			return
		case <-ticker.C:
			p.mu.Lock()
			active := p.proc != nil && !p.paused && p.published
			p.mu.Unlock()
			if active {
				p.consumer.RequestKeyFrame()
			}
		}
	}
}

func (p *agoraPublication) close() {
	p.closeOnce.Do(func() { close(p.closing) })
	p.mu.Lock()
	proc := p.proc
	p.proc = nil
	p.mu.Unlock()
	if p.unregisterPCM != nil {
		p.unregisterPCM()
	}
	if p.consumer != nil {
		_ = p.consumer.Close()
	}
	if proc != nil {
		_ = proc.Close()
	}
}
