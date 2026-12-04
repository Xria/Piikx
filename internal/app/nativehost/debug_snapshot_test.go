package nativehost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/app/nativecapture"
)

type debugSnapshotTestStream struct {
	CaptureStream
	frames   chan nativecapture.Frame
	requests chan uint64
	stopped  chan struct{}
	once     sync.Once
	output   nativecapture.OutputProfile
}

func (stream *debugSnapshotTestStream) Read() (nativecapture.Frame, error) {
	select {
	case frame := <-stream.frames:
		return frame, nil
	case <-stream.stopped:
		return nativecapture.Frame{}, io.EOF
	}
}

func (stream *debugSnapshotTestStream) Close() error {
	stream.once.Do(func() { close(stream.stopped) })
	return nil
}

func (stream *debugSnapshotTestStream) Outputs() []nativecapture.OutputProfile {
	return []nativecapture.OutputProfile{stream.output}
}

func (stream *debugSnapshotTestStream) RequestSnapshot(seq uint64) error {
	select {
	case stream.requests <- seq:
		return nil
	case <-stream.stopped:
		return io.ErrClosedPipe
	}
}

func startDebugSnapshotTestHost(t *testing.T, supported bool) (*Session, *debugSnapshotTestStream) {
	t.Helper()
	video := nativecapture.VideoOptions{
		Codec: "vp8", Profile: audioRecoveryProfile(),
		Target: nativecapture.CaptureTarget{Kind: "display", SourceID: "1", Title: "Fixture"},
	}
	stream := &debugSnapshotTestStream{
		frames: make(chan nativecapture.Frame, 2), requests: make(chan uint64, 2), stopped: make(chan struct{}),
		output: nativecapture.OutputProfile{Width: video.Profile.Width, Height: video.Profile.Height,
			Framerate: video.Profile.Framerate, Bitrate: video.Profile.Bitrate},
	}
	active, err := json.Marshal(CaptureState{State: "active", Codec: "vp8",
		Width: stream.output.Width, Height: stream.output.Height, FPS: stream.output.Framerate, Outputs: stream.Outputs()})
	if err != nil {
		t.Fatal(err)
	}
	stream.frames <- nativecapture.Frame{Kind: nativecapture.FrameStatus, Data: active}
	provider := videoCaptureFunc{video: func(context.Context, nativecapture.VideoOptions) (CaptureStream, error) {
		if !supported {
			return struct{ CaptureStream }{stream}, nil
		}
		return stream, nil
	}}
	session, err := Start(t.Context(), Options{ShareID: "snapshot_fixture", Capture: provider, Video: video,
		Profile: QualityProfile{Video: video.Profile, AudioBitrate: 64_000}, EdgeCapacity: 1, BindAddress: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, stream
}

func TestDebugSnapshotSession(t *testing.T) {
	session, stream := startDebugSnapshotTestHost(t, true)
	var imageData bytes.Buffer
	if err := png.Encode(&imageData, image.NewRGBA(image.Rect(0, 0, 5, 3))); err != nil {
		t.Fatal(err)
	}
	type result struct {
		snapshot DebugSnapshot
		err      error
	}
	begin := func(wantSeq uint64) <-chan result {
		t.Helper()
		done := make(chan result, 1)
		go func() {
			snapshot, err := session.CaptureDebugSnapshot(t.Context())
			done <- result{snapshot, err}
		}()
		select {
		case seq := <-stream.requests:
			if seq != wantSeq {
				t.Fatalf("request sequence = %d, want %d", seq, wantSeq)
			}
		case <-time.After(time.Second):
			t.Fatal("capture stream did not receive a snapshot request")
		}
		return done
	}

	first := begin(1)
	if _, err := session.CaptureDebugSnapshot(t.Context()); !errors.Is(err, ErrDebugSnapshotUnavailable) {
		t.Fatalf("concurrent request = %v", err)
	}
	select {
	case seq := <-stream.requests:
		t.Fatalf("second request reached the stream while the first was pending: %d", seq)
	default:
	}
	stream.frames <- nativecapture.Frame{Kind: nativecapture.FrameSnapshot, SnapshotSeq: 99}
	stream.frames <- nativecapture.Frame{Kind: nativecapture.FrameSnapshot, SnapshotSeq: 1,
		Width: 5, Height: 3, HDR: true, Data: imageData.Bytes()}
	if got := <-first; got.err != nil || got.snapshot.Width != 5 || got.snapshot.Height != 3 ||
		!got.snapshot.HDR || !bytes.Equal(got.snapshot.PNG, imageData.Bytes()) {
		t.Fatalf("snapshot = %+v, error = %v", got.snapshot, got.err)
	}

	empty := begin(2)
	stream.frames <- nativecapture.Frame{Kind: nativecapture.FrameSnapshot, SnapshotSeq: 2}
	if got := <-empty; !errors.Is(got.err, ErrDebugSnapshotUnavailable) {
		t.Fatalf("empty snapshot = %v", got.err)
	}

	pending := begin(3)
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-pending:
		if !errors.Is(got.err, ErrDebugSnapshotUnavailable) {
			t.Fatalf("pending snapshot after close = %v", got.err)
		}
	case <-time.After(time.Second):
		t.Fatal("closing the session did not wake the pending snapshot")
	}
}

func TestDebugSnapshotUnsupportedStream(t *testing.T) {
	session, _ := startDebugSnapshotTestHost(t, false)
	if _, err := session.CaptureDebugSnapshot(t.Context()); !errors.Is(err, ErrDebugSnapshotUnsupported) {
		t.Fatalf("unsupported stream = %v", err)
	}
}
