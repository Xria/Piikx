package nativehost

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/app/nativeagora"
	"github.com/TNTcraftHIM/Piik/internal/app/nativeaudio"
	"github.com/TNTcraftHIM/Piik/internal/app/nativecapture"
)

type agoraCaptureStream struct {
	*debugSnapshotTestStream
	idr     chan int
	bitrate chan uint32
}

func (stream *agoraCaptureStream) RequestKeyFrame(layer int) error {
	select {
	case stream.idr <- layer:
	default:
	}
	return nil
}
func (stream *agoraCaptureStream) SetOutputActive(int, bool) error { return nil }
func (stream *agoraCaptureStream) SetOutputBitrate(_ int, bitrate uint32) error {
	stream.bitrate <- bitrate
	return nil
}

type agoraCapture struct {
	CaptureProvider
	video *agoraCaptureStream
	audio *debugSnapshotTestStream
}

func (capture agoraCapture) Video(context.Context, nativecapture.VideoOptions) (CaptureStream, error) {
	return capture.video, nil
}
func (capture agoraCapture) Audio(context.Context, nativecapture.CaptureTarget, *nativecapture.CaptureTarget) (CaptureStream, error) {
	return capture.audio, nil
}

type agoraMediaFrame struct {
	at                 int64
	width, height, fps uint32
	key                bool
}
type agoraPCMFrame struct {
	at         int64
	lastSample uint16
}
type agoraFake struct {
	video   chan agoraMediaFrame
	audio   chan agoraPCMFrame
	renewed string
	state   [2]bool
	closed  atomic.Int32
}

func (fake *agoraFake) SendVideo(_ []byte, key bool, at int64, w, h, fps uint32) {
	fake.video <- agoraMediaFrame{at, w, h, fps, key}
}
func (fake *agoraFake) SendAudio(pcm []byte, at int64) {
	fake.audio <- agoraPCMFrame{at, binary.LittleEndian.Uint16(pcm[len(pcm)-2:])}
}
func (fake *agoraFake) RenewToken(token string) error { fake.renewed = token; return nil }
func (fake *agoraFake) SetPublishState(paused, published bool) error {
	fake.state = [2]bool{paused, published}
	return nil
}
func (fake *agoraFake) Close() error { fake.closed.Add(1); return nil }

func agoraTestHost(t *testing.T, launcher nativeagora.Launcher) (*Session, agoraCapture, chan Event) {
	t.Helper()
	profile := nativecapture.VideoProfile{Width: 1920, Height: 1080, Framerate: 30, Bitrate: 6_500_000, Preference: "balanced"}
	videoOptions := nativecapture.VideoOptions{Codec: "h264", SingleOutput: true, Profile: profile,
		Target: nativecapture.CaptureTarget{Kind: "display", SourceID: "1", Title: "Fixture"}}
	video := &agoraCaptureStream{
		debugSnapshotTestStream: &debugSnapshotTestStream{frames: make(chan nativecapture.Frame, 8), stopped: make(chan struct{}),
			output: nativecapture.OutputProfile{Width: profile.Width, Height: profile.Height, Framerate: profile.Framerate, Bitrate: profile.Bitrate}},
		idr: make(chan int, 8), bitrate: make(chan uint32, 8),
	}
	audio := &debugSnapshotTestStream{frames: make(chan nativecapture.Frame, 8), stopped: make(chan struct{})}
	capture := agoraCapture{video: video, audio: audio}
	status, _ := json.Marshal(CaptureState{State: "active", Codec: "h264", HardwareOnly: true, ProfileLevelID: "64002a",
		Width: profile.Width, Height: profile.Height, FPS: profile.Framerate, Outputs: video.Outputs()})
	video.frames <- nativecapture.Frame{Kind: nativecapture.FrameStatus, Data: status}
	events := make(chan Event, 16)
	session, err := Start(t.Context(), Options{
		ShareID: "share_agora", Capture: capture, Video: videoOptions, AgoraLauncher: launcher,
		Profile: QualityProfile{Video: profile, AudioBitrate: 128_000}, AudioEnabled: true,
		EdgeCapacity: 3, BindAddress: "127.0.0.1:0",
		Events: func(_ context.Context, event Event) {
			if strings.HasPrefix(event.Type, "agora-") {
				events <- event
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, capture, events
}

func agoraTestConfig() AgoraPublicationConfig {
	return AgoraPublicationConfig{AppID: strings.Repeat("a", 32), Channel: "test-agora-channel",
		UID: 679562, Token: "test-agora-token", EncryptionSecret: strings.Repeat("b", 48),
		EncryptionSalt: base64.StdEncoding.EncodeToString(make([]byte, 32)), MaxBitrate: 6_500_000}
}

func waitAgoraValue[T any](t *testing.T, channel <-chan T) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Agora fixture")
		var zero T
		return zero
	}
}

func writeAgoraVideo(capture agoraCapture, at time.Duration, width, height uint32) {
	capture.video.frames <- nativecapture.Frame{Kind: nativecapture.FrameBegin, Timestamp: at, Duration: time.Second / 30}
	capture.video.frames <- nativecapture.Frame{Kind: nativecapture.FrameH264, Width: width, Height: height, Timestamp: at,
		Duration: time.Second / 30, KeyFrame: true, Data: []byte{0, 0, 0, 1, 0x65, 0x80}}
}

func TestAgoraPublicationLifecycle(t *testing.T) {
	fake := &agoraFake{video: make(chan agoraMediaFrame, 8), audio: make(chan agoraPCMFrame, 8)}
	var handlers nativeagora.Handlers
	config := agoraTestConfig()
	session, capture, events := agoraTestHost(t, func(_ context.Context, _ string, start nativeagora.StartConfig, h nativeagora.Handlers) (nativeagora.Session, error) {
		handlers = h
		if start.Token != config.Token || start.Width != 1920 || start.Height != 1080 || start.FPS != 30 ||
			!start.Audio || start.AudioBitrate != 128_000 || start.TargetBitrateKbps != 6500 {
			t.Error("unexpected Agora start parameters")
		}
		h.OnState(nativeagora.StateEvent{State: "joined"})
		h.OnState(nativeagora.StateEvent{State: "connected", Stage: "connection"})
		return fake, nil
	})
	const generation, connection = "agora_generation", "agora_connection"
	before := time.Now().UnixMilli()
	media, err := session.PrepareAgoraPublication(t.Context(), generation, connection, config)
	if err != nil || !media.Audio || media.Layers[0].Width != 1920 {
		t.Fatalf("prepare = %+v, %v", media, err)
	}
	waitAgoraValue(t, capture.video.idr)
	if event := waitAgoraValue(t, events); event.State != "connected" || !event.Current() {
		t.Fatalf("expected current connected event, got %s", event.State)
	}
	handlers.OnUplinkTarget(2_000_000)
	previousVideo := before
	for _, pts := range []time.Duration{time.Millisecond, 34 * time.Millisecond} {
		writeAgoraVideo(capture, pts, 1920, 1080)
		frame := waitAgoraValue(t, fake.video)
		if frame.width != 1920 || frame.height != 1080 || frame.fps != 30 || !frame.key {
			t.Fatalf("forwarded video = %+v", frame)
		}
		if after := time.Now().UnixMilli(); frame.at < previousVideo || frame.at > after {
			t.Fatalf("video timestamp with capture PTS %v = %d, want Unix ms in [%d, %d]", pts, frame.at, previousVideo, after)
		}
		previousVideo = frame.at
	}
	if bitrate := waitAgoraValue(t, capture.video.bitrate); bitrate != 2_000_000 {
		t.Fatalf("encoder demand = %d", bitrate)
	}
	if err := session.SetVolume(0.5); err != nil {
		t.Fatal(err)
	}
	pcm := make([]byte, nativeaudio.FrameBytes)
	binary.LittleEndian.PutUint16(pcm[len(pcm)-2:], 1000)
	previousAudio := before
	for range 2 {
		capture.audio.frames <- nativecapture.Frame{Kind: nativecapture.FramePCM, Duration: 20 * time.Millisecond, Data: pcm}
		frame := waitAgoraValue(t, fake.audio)
		if frame.lastSample != 500 {
			t.Fatalf("forwarded audio = %+v", frame)
		}
		if after := time.Now().UnixMilli(); frame.at < previousAudio || frame.at > after {
			t.Fatalf("audio timestamp = %d, want Unix ms in [%d, %d]", frame.at, previousAudio, after)
		}
		previousAudio = frame.at
	}

	handlers.OnIntraRequest(1)
	if slot := waitAgoraValue(t, capture.video.idr); slot != 0 {
		t.Fatalf("intra request slot = %d", slot)
	}
	handlers.OnTokenWillExpire()
	if event := waitAgoraValue(t, events); event.Type != "agora-publication-token-expiring" ||
		event.State != "" || event.Stage != "" || event.AgoraStats != nil || !event.Current() {
		t.Fatal("token expiry event carried unrelated fields")
	}
	if err := session.RenewAgoraToken(generation, connection, "replacement-token"); err != nil || fake.renewed != "replacement-token" {
		t.Fatal("token was not renewed")
	}

	paused, published := true, false
	maxBitrate := uint32(3_500_000)
	media, err = session.UpdateAgoraPublication(generation, connection, &maxBitrate, &paused, &published)
	if err != nil || media.Layers[0].Bitrate != maxBitrate || fake.state != [2]bool{true, false} {
		t.Fatalf("withdrawal failed: %v", err)
	}
	if err = session.audioSource.WritePCM(pcm, 20*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fake.audio:
		t.Fatal("audio was forwarded while withdrawn")
	default:
	}
	paused, published = false, true
	if _, err = session.UpdateAgoraPublication(generation, connection, nil, &paused, &published); err != nil || fake.state != [2]bool{false, true} {
		t.Fatal("resume failed", err)
	}
	waitAgoraValue(t, capture.video.idr)
	handlers.OnStats(nativeagora.StatsEvent{WindowMs: 2000, TargetBitrateBps: 2_000_000, TxVideoKBitRate: 1220,
		TxAudioKBitRate: 96, PushedVideoKbps: 1100.5, PushedFPS: 29.5, LastmileDelay: 20,
		Width: 1920, Height: 1080, Published: true}, 4, 8)
	sample := waitAgoraValue(t, events).AgoraStats
	if sample == nil || sample.RequestedBitrate != maxBitrate || sample.SendBitrate != 1_220_000 ||
		sample.AudioSendBitrate != 96_000 || sample.PushedBitrate != 1_100_500 || sample.SendFrameRate != 29.5 ||
		sample.RttMs != 20 || sample.H264Profile != "64002a" || sample.DroppedVideoFrames != 4 || sample.DroppedAudioFrames != 8 {
		t.Fatalf("unexpected Agora stats %+v", sample)
	}

	handlers.OnState(nativeagora.StateEvent{State: "failed", Reason: 2, ErrorCode: 7, Stage: "encryption"})
	handlers.OnState(nativeagora.StateEvent{State: "failed", Stage: "connection"})
	if event := waitAgoraValue(t, events); event.State != "failed" || event.Stage != "encryption" ||
		event.Reason != 2 || event.ErrorCode != 7 || !event.Current() {
		t.Fatal("failure event did not retain diagnostics and delivery authority")
	}
	session.CloseAgoraPublication(generation, connection)
	if fake.closed.Load() != 1 || session.agora(generation, connection) != nil || session.currentStream() != capture.video {
		t.Fatal("failure did not retire only Agora")
	}
	select {
	case <-events:
		t.Fatal("duplicate terminal event")
	default:
	}
}

func TestAgoraPublicationRepeatsKeyframes(t *testing.T) {
	previous := agoraKeyframeInterval
	agoraKeyframeInterval = 20 * time.Millisecond
	t.Cleanup(func() { agoraKeyframeInterval = previous })
	fake := &agoraFake{video: make(chan agoraMediaFrame, 8), audio: make(chan agoraPCMFrame, 8)}
	session, capture, _ := agoraTestHost(t, func(_ context.Context, _ string, _ nativeagora.StartConfig, h nativeagora.Handlers) (nativeagora.Session, error) {
		h.OnState(nativeagora.StateEvent{State: "joined"})
		h.OnState(nativeagora.StateEvent{State: "connected", Stage: "connection"})
		return fake, nil
	})
	const generation, connection = "agora_generation", "agora_keyframes"
	if _, err := session.PrepareAgoraPublication(t.Context(), generation, connection, agoraTestConfig()); err != nil {
		t.Fatal(err)
	}
	// The join request, then repeats without any Agora intra request.
	for range 3 {
		waitAgoraValue(t, capture.video.idr)
	}
	quiet := func() bool {
		time.Sleep(3 * agoraKeyframeInterval)
		for len(capture.video.idr) > 0 {
			<-capture.video.idr
		}
		time.Sleep(5 * agoraKeyframeInterval)
		return len(capture.video.idr) == 0
	}
	paused := true
	if _, err := session.UpdateAgoraPublication(generation, connection, nil, &paused, nil); err != nil {
		t.Fatal(err)
	}
	if !quiet() {
		t.Fatal("a paused publication kept requesting key frames")
	}
	paused = false
	if _, err := session.UpdateAgoraPublication(generation, connection, nil, &paused, nil); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		waitAgoraValue(t, capture.video.idr)
	}
	session.CloseAgoraPublication(generation, connection)
	if !quiet() {
		t.Fatal("a closed publication kept requesting key frames")
	}
}

func TestAgoraResizeAndJoinCancellation(t *testing.T) {
	active := &agoraFake{video: make(chan agoraMediaFrame, 2)}
	joined := make(chan struct{}, 2)
	session, capture, events := agoraTestHost(t, func(ctx context.Context, _ string, config nativeagora.StartConfig, _ nativeagora.Handlers) (nativeagora.Session, error) {
		if config.Paused {
			joined <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return active, nil
	})
	config := agoraTestConfig()
	if _, err := session.PrepareAgoraPublication(t.Context(), "agora_generation", "agora_resize", config); err != nil {
		t.Fatal(err)
	}
	writeAgoraVideo(capture, time.Second, 2560, 1440)
	if event := waitAgoraValue(t, events); event.State != "failed" || event.Stage != "picture-too-large" ||
		len(active.video) != 0 || active.closed.Load() != 1 {
		t.Fatal("1440p resize did not fail only the Agora publication")
	}
	if err := session.source.SetFormat(0, 1920, 1080); err != nil {
		t.Fatal(err)
	}
	config.Paused = true
	for _, closeShare := range []bool{false, true} {
		done := make(chan error, 1)
		go func() {
			_, err := session.PrepareAgoraPublication(t.Context(), "agora_generation", "agora_pending", config)
			done <- err
		}()
		waitAgoraValue(t, joined)
		if closeShare {
			if err := session.Close(); err != nil {
				t.Fatal(err)
			}
		} else {
			session.CloseAgoraPublication("agora_generation", "agora_pending")
		}
		if err := waitAgoraValue(t, done); err == nil {
			t.Fatal("canceled helper was installed")
		}
	}
}
