package nativehost

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/app/nativecapture"
)

const debugSnapshotTimeout = 3 * time.Second

var (
	ErrDebugSnapshotUnsupported = nativecapture.ErrSnapshotUnsupported
	ErrDebugSnapshotUnavailable = errors.New("native capture debug snapshot is unavailable")
)

type DebugSnapshot struct {
	PNG    []byte
	Width  int
	Height int
	HDR    bool
}

// CaptureDebugSnapshot requests a PNG from the installed capture generation.
// While one request is pending, another caller receives ErrDebugSnapshotUnavailable.
func (session *Session) CaptureDebugSnapshot(ctx context.Context) (DebugSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, debugSnapshotTimeout)
	defer cancel()

	session.mu.Lock()
	if session.closed || session.ctx.Err() != nil {
		session.mu.Unlock()
		return DebugSnapshot{}, ErrDebugSnapshotUnavailable
	}
	stream, ok := session.stream.(interface{ RequestSnapshot(uint64) error })
	if !ok {
		session.mu.Unlock()
		return DebugSnapshot{}, ErrDebugSnapshotUnsupported
	}
	if err := ctx.Err(); err != nil {
		session.mu.Unlock()
		return DebugSnapshot{}, err
	}
	if session.snapshotPending != nil {
		session.mu.Unlock()
		return DebugSnapshot{}, ErrDebugSnapshotUnavailable
	}
	session.snapshotSeq++
	seq := session.snapshotSeq
	reply := make(chan nativecapture.Frame, 1)
	session.snapshotPending = reply
	session.mu.Unlock()
	defer func() {
		session.mu.Lock()
		if session.snapshotPending == reply {
			session.snapshotPending = nil
		}
		session.mu.Unlock()
	}()

	if err := stream.RequestSnapshot(seq); err != nil {
		if errors.Is(err, ErrDebugSnapshotUnsupported) {
			return DebugSnapshot{}, ErrDebugSnapshotUnsupported
		}
		return DebugSnapshot{}, fmt.Errorf("%w: %w", ErrDebugSnapshotUnavailable, err)
	}
	select {
	case frame := <-reply:
		if len(frame.Data) == 0 {
			return DebugSnapshot{}, ErrDebugSnapshotUnavailable
		}
		return DebugSnapshot{PNG: frame.Data, Width: int(frame.Width), Height: int(frame.Height), HDR: frame.HDR}, nil
	case <-session.ctx.Done():
		return DebugSnapshot{}, ErrDebugSnapshotUnavailable
	case <-ctx.Done():
		return DebugSnapshot{}, ctx.Err()
	}
}

func (session *Session) deliverDebugSnapshot(stream CaptureStream, frame nativecapture.Frame) {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.stream == stream && session.ctx.Err() == nil &&
		session.snapshotPending != nil && frame.SnapshotSeq == session.snapshotSeq {
		session.snapshotPending <- frame
		session.snapshotPending = nil
	}
}

// Called with session.mu held when the installed capture loses its authority.
func (session *Session) retireDebugSnapshotLocked() {
	if session.snapshotPending != nil {
		close(session.snapshotPending)
		session.snapshotPending = nil
	}
}

// CaptureStream is owned by one installed capture generation. Android supplies
// frames in-process; desktop capture retains its supervised process adapter.
type CaptureStream interface {
	Read() (nativecapture.Frame, error)
	Close() error
	Outputs() []nativecapture.OutputProfile
	RequestKeyFrame(int) error
	SetOutputActive(int, bool) error
	SetOutputBitrate(int, uint32) error
}

type CaptureProvider interface {
	Video(context.Context, nativecapture.VideoOptions) (CaptureStream, error)
	Audio(context.Context, nativecapture.CaptureTarget, *nativecapture.CaptureTarget) (CaptureStream, error)
	Microphone(context.Context, string) (CaptureStream, error)
}

type processCapture struct{ executable string }

func (p processCapture) Video(ctx context.Context, options nativecapture.VideoOptions) (CaptureStream, error) {
	stream, err := nativecapture.StartVideo(ctx, p.executable, options)
	if err != nil {
		return nil, err
	}
	return stream, nil
}
func (p processCapture) Audio(ctx context.Context, target nativecapture.CaptureTarget, exclude *nativecapture.CaptureTarget) (CaptureStream, error) {
	stream, err := startAudioCapture(ctx, p.executable, target, exclude)
	if err != nil {
		return nil, err
	}
	return stream, nil
}
func (p processCapture) Microphone(ctx context.Context, device string) (CaptureStream, error) {
	stream, err := nativecapture.StartMicrophone(ctx, p.executable, device)
	if err != nil {
		return nil, err
	}
	return stream, nil
}
