package nativecontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/app/loopback"
	"github.com/TNTcraftHIM/Piik/internal/app/nativeagora"
	"github.com/TNTcraftHIM/Piik/internal/app/nativecapture"
	"github.com/TNTcraftHIM/Piik/internal/app/nativehost"
	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

const agoraIdentity = `"shareId":"share_agora","publicationGeneration":"agora_generation","connectionId":"agora_connection"`
const agoraConfig = `,"agora":{"appId":"0123456789abcdef0123456789abcdef","channel":"private-room-name","uid":8675309,"token":"fixture-credential-one","codec":"h264","publisherUid":8675309,"audienceLevel":1,"encryption":{"mode":"aes-128-gcm2","secret":"0123456789abcdef0123456789abcdef0123456789abcdef","salt":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="}},"maxBitrate":6500000,"paused":false`

func agoraRequest(kind, fields string) []byte {
	return []byte(`{"version":10,"id":"request_agora","type":"` + kind + `",` + agoraIdentity + fields + "}")
}

func TestAgoraStrictRequests(t *testing.T) {
	session := New("", nativecapture.Capabilities{}, false, nil, nil)
	defer session.Close()
	for _, row := range []struct{ name, old, replacement string }{
		{"secret", "0123456789abcdef0123456789abcdef0123456789abcdef", strings.Repeat("a", 64)},
		{"codec", `"codec":"h264"`, `"codec":"vp8"`},
		{"encryption mode", "aes-128-gcm2", "aes-256-gcm2"},
		{"publisher UID", `"publisherUid":8675309`, `"publisherUid":42`},
		{"audience level", `"audienceLevel":1`, `"audienceLevel":3`},
		{"missing paused", `,"paused":false`, ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			assertAgoraProtocolError(t, session, agoraRequest("prepare-agora-publication",
				strings.Replace(agoraConfig, row.old, row.replacement, 1)))
		})
	}
	assertAgoraProtocolError(t, session, agoraRequest("update-agora-publication", ""))
	token, err := json.Marshal("fixture" + string([]byte{0}) + "credential")
	if err != nil {
		t.Fatal(err)
	}
	assertAgoraProtocolError(t, session, agoraRequest("renew-agora-token", `,"token":`+string(token)))
}

func assertAgoraProtocolError(t *testing.T, session *Session, request []byte) {
	t.Helper()
	result, err := session.Handle(t.Context(), request)
	var violation protocolViolation
	if result != nil || !errors.As(err, &violation) {
		t.Fatalf("expected protocol violation, got %T and %v", result, err)
	}
}

type agoraControlCapture struct{ nativehost.CaptureProvider }
type agoraControlStream struct{ *debugSnapshotControlStream }

func (*agoraControlStream) RequestKeyFrame(int) error { return nil }

func (agoraControlCapture) Video(_ context.Context, options nativecapture.VideoOptions) (nativehost.CaptureStream, error) {
	outputs := nativecapture.ScreenShareOutputs(options.Profile)
	if options.SingleOutput {
		outputs = outputs[len(outputs)-1:]
	}
	stream := &agoraControlStream{&debugSnapshotControlStream{
		outputs: outputs, frames: make(chan nativecapture.Frame, 1), stopped: make(chan struct{}),
	}}
	status, err := json.Marshal(nativehost.CaptureState{State: "active", Codec: "h264", HardwareOnly: true, ProfileLevelID: "64002a",
		Width: options.Profile.Width, Height: options.Profile.Height, FPS: options.Profile.Framerate, Outputs: outputs})
	if err != nil {
		return nil, err
	}
	stream.frames <- nativecapture.Frame{Kind: nativecapture.FrameStatus, Data: status}
	return stream, nil
}

type agoraControlHelper struct {
	nativeagora.Session
	renewed string
	state   [2]bool
	closed  int
}

func (fake *agoraControlHelper) RenewToken(token string) error { fake.renewed = token; return nil }
func (fake *agoraControlHelper) SetPublishState(paused, published bool) error {
	fake.state = [2]bool{paused, published}
	return nil
}
func (fake *agoraControlHelper) Close() error { fake.closed++; return nil }

type agoraLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (log *agoraLogBuffer) Write(data []byte) (int, error) {
	log.mu.Lock()
	defer log.mu.Unlock()
	return log.buf.Write(data)
}
func (log *agoraLogBuffer) String() string {
	log.mu.Lock()
	defer log.mu.Unlock()
	return log.buf.String()
}

func receiveAgoraControl[T any](t *testing.T, channel <-chan T) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Agora control")
		var zero T
		return zero
	}
}

func TestAgoraControlLifecycle(t *testing.T) {
	var logs agoraLogBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)
	session := newSession("", nativecapture.Capabilities{VideoCapture: true}, false, nil, nil, agoraControlCapture{}, nil)
	defer session.Close()
	fake := &agoraControlHelper{}
	entered := make(chan nativeagora.Handlers, 1)
	allowJoin := make(chan struct{})
	session.SetAgoraProcess("fixture")
	session.agoraLauncher = func(ctx context.Context, path string, config nativeagora.StartConfig, handlers nativeagora.Handlers) (nativeagora.Session, error) {
		if path != "fixture" || config.Token != "fixture-credential-one" || config.TargetBitrateKbps != 5000 {
			t.Error("helper launch parameters did not match")
		}
		entered <- handlers
		select {
		case <-allowJoin:
			return fake, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	start := startShareRequest{Version: loopback.ProtocolVersion, ID: "request_start", Type: "start-share", ShareID: "share_agora",
		Source:       nativecapture.CaptureTarget{Kind: "display", SourceID: "1", Title: "Fixture"},
		EdgeCapacity: 2, Codec: "h264", SingleOutput: true,
		Profile: qualitySettings{Resolution: protocol.QualityResolution{Width: 1920, Height: 1080},
			MaxFramerate: 30, MaxBitrate: 6_500_000, DegradationPreference: "balanced"}}
	payload, err := json.Marshal(start)
	if err != nil {
		t.Fatal(err)
	}
	value, err := awaitControlResponse(t, session, payload)
	if _, ok := value.(shareStartedResponse); !ok || err != nil {
		t.Fatalf("fixture share did not start: %T, %v", value, err)
	}
	handle := func(kind, fields string) any {
		t.Helper()
		value, err := session.Handle(t.Context(), agoraRequest(kind, fields))
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	if immediate := handle("prepare-agora-publication", agoraConfig+`,"maxVideoBitratePerEdge":5000000`); immediate != nil {
		t.Fatalf("Agora join responded synchronously: %T", immediate)
	}
	handlers := receiveAgoraControl(t, entered)
	options, err := session.Handle(t.Context(), []byte(`{"version":10,"id":"request_options","type":"capture-options"}`))
	if _, ok := options.(captureOptionsResponse); !ok || err != nil {
		t.Fatalf("capture options blocked by join: %T, %v", options, err)
	}
	close(allowJoin)
	ready, ok := deliveredControlValue(receiveAgoraControl(t, session.Events())).(publicationResponse)
	if !ok || ready.Type != "agora-publication-ready" || ready.Media.Codec != "h264" ||
		len(ready.Media.Layers) != 1 || ready.Media.Layers[0].Width != 1920 || ready.Media.Layers[0].Bitrate != 5_000_000 {
		t.Fatalf("invalid ready response: %+v", ready)
	}
	ack, ok := handle("renew-agora-token", `,"token":"fixture-credential-two"`).(responseEnvelope)
	if !ok || ack.Type != "agora-token-renewed" || fake.renewed != "fixture-credential-two" {
		t.Fatal("renewal did not reach helper")
	}
	updated, ok := handle("update-agora-publication", `,"maxBitrate":4000000,"paused":true,"published":false`).(publicationResponse)
	if !ok || updated.Type != "agora-publication-updated" || len(updated.Media.Layers) != 1 ||
		updated.Media.Layers[0].Bitrate != 4_000_000 || fake.state != [2]bool{true, false} {
		t.Fatal("update did not apply to helper and media")
	}
	setLimit := []byte(`{"version":10,"id":"request_limit","type":"set-upload-limit","shareId":"share_agora","maxVideoBitratePerEdge":3000000}`)
	if result, err := session.Handle(t.Context(), setLimit); err != nil || result.(responseEnvelope).Type != "upload-limit-set" {
		t.Fatalf("Agora source rejected upload limit: %v, %v", result, err)
	}
	updated, ok = handle("update-agora-publication", `,"maxBitrate":6000000`).(publicationResponse)
	if !ok || updated.Media.Layers[0].Bitrate != 3_000_000 || fake.state != [2]bool{true, false} {
		t.Fatal("bitrate-only update escaped the cap or changed publish state")
	}

	handlers.OnState(nativeagora.StateEvent{State: "reconnecting", Reason: 2, ErrorCode: 3, Stage: "connection"})
	handlers.OnTokenWillExpire()
	handlers.OnStats(nativeagora.StatsEvent{WindowMs: 2000, PushedFPS: 29}, 1, 2)
	for _, fields := range [][]string{
		{`"type":"agora-publication-state"`, `"state":"reconnecting"`, `"reason":2`, `"errorCode":3`, `"stage":"connection"`},
		{`"type":"agora-publication-token-expiring"`},
		{`"type":"agora-publication-stats"`, `"sendFrameRate":29`, `"droppedAudioFrames":2`},
	} {
		event := deliveredControlValue(receiveAgoraControl(t, session.Events()))
		payload, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		for _, field := range append(fields, `"shareId":"share_agora"`, `"publicationGeneration":"agora_generation"`,
			`"connectionId":"agora_connection"`) {
			if !bytes.Contains(payload, []byte(field)) {
				t.Fatalf("event missing %s: %s", field, payload)
			}
		}
		assertAgoraRedacted(t, string(payload))
	}
	for range 2 {
		ack, ok := handle("close-agora-publication", "").(responseEnvelope)
		if !ok || ack.Type != "agora-publication-closed" {
			t.Fatalf("invalid close ACK: %+v", ack)
		}
	}
	if fake.closed != 1 {
		t.Fatalf("helper closed %d times", fake.closed)
	}
	if debug := logs.String(); !strings.Contains(debug, "native-request-started") || !strings.Contains(debug, "agora-publication") {
		t.Fatal("Agora request and helper debug messages were not captured")
	} else {
		assertAgoraRedacted(t, debug)
	}
}

func assertAgoraRedacted(t *testing.T, value string) {
	t.Helper()
	for _, credential := range []string{
		`"token":`, `"secret":`, `"salt":`, `"channel":`, `"uid":`,
		"fixture-credential-one", "fixture-credential-two", "private-room-name", "8675309",
		"0123456789abcdef0123456789abcdef", "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=",
	} {
		if strings.Contains(value, credential) {
			t.Fatal("Agora credentials appeared in an event or debug output")
		}
	}
}
