package nativecontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/app/loopback"
	"github.com/TNTcraftHIM/Piik/internal/app/nativecapture"
	"github.com/TNTcraftHIM/Piik/internal/app/nativehost"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type debugSnapshotControlCapture struct {
	CaptureProvider
	png       []byte
	supported bool
}

func (capture debugSnapshotControlCapture) Video(_ context.Context, options nativecapture.VideoOptions) (nativehost.CaptureStream, error) {
	outputs := nativecapture.ScreenShareOutputs(options.Profile)
	stream := &debugSnapshotControlStream{
		outputs: outputs, frames: make(chan nativecapture.Frame, 1), stopped: make(chan struct{}), png: capture.png,
	}
	status, err := json.Marshal(nativehost.CaptureState{State: "active", Codec: "vp8",
		Width: options.Profile.Width, Height: options.Profile.Height, FPS: options.Profile.Framerate, Outputs: outputs})
	if err != nil {
		return nil, err
	}
	stream.frames <- nativecapture.Frame{Kind: nativecapture.FrameStatus, Data: status}
	if !capture.supported {
		return struct{ nativehost.CaptureStream }{stream}, nil
	}
	return stream, nil
}

type debugSnapshotControlStream struct {
	nativehost.CaptureStream
	outputs []nativecapture.OutputProfile
	frames  chan nativecapture.Frame
	stopped chan struct{}
	png     []byte
	once    sync.Once
}

func (stream *debugSnapshotControlStream) Read() (nativecapture.Frame, error) {
	select {
	case frame := <-stream.frames:
		return frame, nil
	case <-stream.stopped:
		return nativecapture.Frame{}, io.EOF
	}
}

func (stream *debugSnapshotControlStream) Close() error {
	stream.once.Do(func() { close(stream.stopped) })
	return nil
}

func (stream *debugSnapshotControlStream) Outputs() []nativecapture.OutputProfile {
	return stream.outputs
}

func (stream *debugSnapshotControlStream) RequestSnapshot(seq uint64) error {
	stream.frames <- nativecapture.Frame{Kind: nativecapture.FrameSnapshot, SnapshotSeq: seq,
		Width: 5, Height: 3, HDR: true, Data: stream.png}
	return nil
}

func TestDebugSnapshotControl(t *testing.T) {
	const origin = "https://site.example"
	var imageData bytes.Buffer
	if err := png.Encode(&imageData, image.NewRGBA(image.Rect(0, 0, 5, 3))); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		name, platform string
		streamSupports bool
	}{
		{"capture", "windows", true},
		{"unsupported-platform", "linux", true},
		{"unsupported-stream", "windows", false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			capabilities := nativecapture.Capabilities{Platform: fixture.platform, VideoCapture: true, SoftwareVP8: true}
			server, err := loopback.Start(ctx, loopback.Options{
				AllowedOrigins: []string{origin},
				NativeMedia:    loopback.NativeMediaCapabilities{DebugSnapshot: capabilities.Summary().DebugSnapshot},
				NewControl: func() loopback.ControlSession {
					return NewWithCapture(capabilities, false, nil, debugSnapshotControlCapture{
						png: imageData.Bytes(), supported: fixture.streamSupports,
					})
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			endpoint := server.Endpoint()
			connection, _, err := websocket.Dial(ctx, strings.Replace(endpoint.URL, "http:", "ws:", 1)+"/control",
				&websocket.DialOptions{HTTPHeader: http.Header{"Origin": {origin}},
					Subprotocols: []string{loopback.ControlSubprotocol + "." + endpoint.InstanceToken}})
			if err != nil {
				t.Fatal(err)
			}
			defer connection.CloseNow()

			send := func(id, kind, fields string) {
				t.Helper()
				payload := `{"version":10,"id":"` + id + `","type":"` + kind + `"` + fields + `}`
				if err := wsjson.Write(ctx, connection, json.RawMessage(payload)); err != nil {
					t.Fatal(err)
				}
			}
			type snapshotReply struct {
				captureDebugSnapshotResponse
				Code string `json:"code"`
			}
			receive := func(id string) snapshotReply {
				t.Helper()
				for {
					var result snapshotReply
					if err := wsjson.Read(ctx, connection, &result); err != nil {
						t.Fatalf("control response %s: %v", id, err)
					}
					if result.ID == id {
						return result
					}
				}
			}
			send("request_hello", "hello", "")
			if got := receive("request_hello"); got.Type != "ready" {
				t.Fatalf("hello response = %q", got.Type)
			}
			send("request_start", "start-share", `,"shareId":"share_fixture","source":{"kind":"display","sourceId":"1","title":"Fixture"},"edgeCapacity":1,"codec":"vp8","profile":{"resolution":{"width":1280,"height":720},"maxFramerate":30,"maxBitrate":2000000,"degradationPreference":"balanced"}`)
			if got := receive("request_start"); got.Type != "share-started" {
				t.Fatalf("start response = %q (%s)", got.Type, got.Code)
			}
			send("request_wrong", "capture-debug-snapshot", `,"shareId":"wrong_share"`)
			if got := receive("request_wrong"); got.Type != "request-failed" || got.Code != "share-not-active" {
				t.Fatalf("wrong share response = %q (%s)", got.Type, got.Code)
			}
			send("request_capture", "capture-debug-snapshot", `,"shareId":"share_fixture"`)
			got := receive("request_capture")
			if fixture.name != "capture" {
				if got.Type != "request-failed" || got.Code != "debug-snapshot-unsupported" {
					t.Fatalf("unsupported capture response = %q (%s)", got.Type, got.Code)
				}
				send("request_ping", "ping", "")
				if got := receive("request_ping"); got.Type != "pong" {
					t.Fatalf("ping response = %q", got.Type)
				}
				return
			}
			if got.Type != "debug-snapshot-captured" || !got.OK || got.SnapshotToken == "" ||
				got.Width != 5 || got.Height != 3 || !got.HDR {
				t.Fatalf("capture response = type %q, ok %t, token present %t, %dx%d, hdr %t",
					got.Type, got.OK, got.SnapshotToken != "", got.Width, got.Height, got.HDR)
			}
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.URL+"/debug-snapshot", nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Origin", origin)
			request.Header.Set("Authorization", "Bearer "+got.SnapshotToken)
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != http.StatusOK || !bytes.Equal(body, imageData.Bytes()) {
				t.Fatalf("stored snapshot GET = %d, bytes = %d, error = %v", response.StatusCode, len(body), err)
			}
			send("request_invalid", "capture-debug-snapshot", `,"shareId":"share_fixture","extra":true`)
			if _, _, err := connection.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
				t.Fatalf("unknown snapshot field did not trigger strict protocol validation: %v", err)
			}
		})
	}
}
