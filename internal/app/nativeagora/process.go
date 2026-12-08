package nativeagora

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

const (
	joinTimeout    = 15 * time.Second
	stopTimeout    = 2 * time.Second
	videoQueueSize = 8
	audioQueueSize = 16
)

type Session interface {
	SendVideo(data []byte, keyFrame bool, captureTimeMs int64, width, height, fps uint32)
	SendAudio(pcm []byte, renderTimeMs int64)
	RenewToken(token string) error
	SetPublishState(paused, published bool) error
	Close() error
}

type Launcher func(context.Context, string, StartConfig, Handlers) (Session, error)

type Handlers struct {
	OnState           func(StateEvent)
	OnUplinkTarget    func(uint32)
	OnIntraRequest    func(uint64)
	OnTokenWillExpire func()
	OnStats           func(stats StatsEvent, droppedVideo, droppedAudio uint64)
	OnError           func(ErrorEvent)
	OnDiagnostic      func(DiagnosticEvent)
	OnKeyframeNeeded  func()
}

type control struct {
	kind  byte
	value any
}

type Process struct {
	handlers     Handlers
	controls     chan control
	video        chan Frame
	audio        chan Frame
	stop         chan struct{}
	done         chan struct{}
	joined       chan error
	joinOnce     sync.Once
	stopping     atomic.Bool
	droppedVideo atomic.Uint64
	droppedAudio atomic.Uint64

	mu               sync.Mutex
	awaitingKeyframe bool
	closeErr         error // Published by done.
}

func StartProcess(ctx context.Context, executable string, config StartConfig, handlers Handlers) (*Process, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !Available(executable) {
		return nil, errors.New("Agora helper runtime unavailable")
	}
	command := exec.Command(executable)
	configureProcess(command)
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, errors.New("could not open Agora helper stdin")
	}
	// Own the read end so Wait cannot cut off the final frames.
	stdout, childOutput, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, errors.New("could not open Agora helper stdout")
	}
	command.Stdout = childOutput
	err = command.Start()
	_ = childOutput.Close()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, errors.New("could not start Agora helper")
	}
	cleanup, err := attachProcess(command)
	if err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		_ = stdout.Close()
		return nil, errors.New("could not attach Agora helper to job")
	}
	wait := func() error {
		defer cleanup()
		return command.Wait()
	}
	return startPipes(ctx, stdin, stdout, wait, command.Process.Kill, config, handlers)
}

func startPipes(ctx context.Context, stdin io.WriteCloser, stdout io.ReadCloser, waitFn, killFn func() error,
	config StartConfig, handlers Handlers) (*Process, error) {
	process := &Process{
		handlers: handlers, controls: make(chan control, 16),
		video: make(chan Frame, videoQueueSize), audio: make(chan Frame, audioQueueSize),
		stop: make(chan struct{}), done: make(chan struct{}), joined: make(chan error, 1),
	}
	process.controls <- control{TypeStart, config}

	readerDone, writerDone := make(chan struct{}), make(chan struct{})
	go func() {
		event := process.read(stdout)
		close(readerDone)
		if event.State == "failed" {
			process.fail(event)
		} else if event.State == "stopped" && process.handlers.OnState != nil {
			process.handlers.OnState(event)
		}
	}()
	go func() {
		defer close(writerDone)
		defer stdin.Close()
		defer process.discardQueued()
		process.write(stdin)
	}()
	waited := make(chan error, 1)
	go func() { waited <- waitFn() }()
	go process.finish(stdin, stdout, waited, readerDone, writerDone, killFn)

	timer := time.NewTimer(joinTimeout)
	defer timer.Stop()
	var err error
	select {
	case err = <-process.joined:
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = errors.New("Agora helper join timed out")
	}
	if err != nil {
		_ = process.Close()
		return nil, err
	}
	return process, nil
}

func (p *Process) SendVideo(data []byte, keyFrame bool, captureTimeMs int64, width, height, fps uint32) {
	if len(data) == 0 || len(data) > maxVideoPayload-videoPrefix {
		return
	}
	p.mu.Lock()
	if p.stopping.Load() {
		p.mu.Unlock()
		return
	}
	if !keyFrame && (p.awaitingKeyframe || len(p.video) == cap(p.video)) {
		request := !p.awaitingKeyframe
		p.awaitingKeyframe = true
		p.droppedVideo.Add(1)
		p.mu.Unlock()
		if request && p.handlers.OnKeyframeNeeded != nil {
			p.handlers.OnKeyframeNeeded()
		}
		return
	}
	var flags uint16
	if keyFrame {
		flags = FlagKeyFrame
		p.awaitingKeyframe = false
		if len(p.video) == cap(p.video) {
			select {
			case <-p.video:
				p.droppedVideo.Add(1)
			default:
			}
		}
	}
	payload, _ := EncodeVideoPayload(captureTimeMs, width, height, fps, data)
	p.video <- Frame{Type: TypeVideoFrame, Flags: flags, Payload: payload}
	p.mu.Unlock()
}

func (p *Process) SendAudio(pcm []byte, renderTimeMs int64) {
	if len(pcm) != audio10ms && len(pcm) != 2*audio10ms {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopping.Load() {
		return
	}
	if len(p.audio) == cap(p.audio) {
		select {
		case <-p.audio:
			p.droppedAudio.Add(1)
		default:
		}
	}
	payload, _ := EncodeAudioPayload(renderTimeMs, pcm)
	p.audio <- Frame{Type: TypeAudioPCM, Payload: payload}
}

func (p *Process) RenewToken(token string) error {
	if !validToken(token) {
		return errors.New("invalid Agora renewal token")
	}
	return p.enqueue(control{TypeRenewToken, struct {
		Token string `json:"token"`
	}{token}})
}

func (p *Process) SetPublishState(paused, published bool) error {
	return p.enqueue(control{TypeSetPublishState, struct {
		Paused    bool `json:"paused"`
		Published bool `json:"published"`
	}{paused, published}})
}

func (p *Process) enqueue(message control) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopping.Load() {
		return io.ErrClosedPipe
	}
	select {
	case p.controls <- message:
		return nil
	default:
		return errors.New("Agora helper control queue is full")
	}
}

func (p *Process) discardQueued() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.controls) != 0 {
		<-p.controls
	}
	for len(p.video) != 0 {
		<-p.video
	}
	for len(p.audio) != 0 {
		<-p.audio
	}
}

func (p *Process) write(stdin io.Writer) {
	write := func(frame Frame) bool {
		if WriteFrame(stdin, frame) != nil {
			p.fail(StateEvent{State: "failed", Stage: "write"})
			return false
		}
		return true
	}
	writeControl := func(message control) bool {
		payload, err := json.Marshal(message.value)
		if err != nil {
			p.fail(StateEvent{State: "failed", Stage: "write"})
			return false
		}
		if message.kind == TypeStart || message.kind == TypeRenewToken {
			defer clear(payload)
		}
		return write(Frame{Type: message.kind, Payload: payload})
	}
	for {
		if p.stopping.Load() {
			_ = WriteFrame(stdin, Frame{Type: TypeStop})
			return
		}
		select {
		case control := <-p.controls:
			if !writeControl(control) {
				return
			}
			continue
		default:
		}
		select {
		case <-p.stop:
			continue
		case control := <-p.controls:
			if !writeControl(control) {
				return
			}
		case frame := <-p.video:
			if !write(frame) {
				return
			}
		case frame := <-p.audio:
			if !write(frame) {
				return
			}
		}
	}
}

func (p *Process) read(stdout io.Reader) StateEvent {
	for {
		frame, err := ReadFrame(stdout)
		if err != nil {
			stage := "read"
			if errors.Is(err, io.EOF) {
				stage = "eof"
			}
			return StateEvent{State: "failed", Stage: stage}
		}
		if frame.Type == TypeState {
			var event StateEvent
			if decodeEvent(frame.Payload, &event) {
				event.Stage = safeStage(event.Stage)
				switch event.State {
				case "failed":
					return event
				case "stopped":
					if p.stopping.Load() {
						return event
					}
					return StateEvent{State: "failed", Stage: "unexpected-stop"}
				case "joined", "connected", "reconnecting", "disconnected":
					if !p.stopping.Load() {
						if event.State == "joined" {
							p.joinOnce.Do(func() { p.joined <- nil })
						}
						if p.handlers.OnState != nil {
							p.handlers.OnState(event)
						}
					}
					continue
				}
			}
		} else if p.readEvent(frame) {
			continue
		}
		return StateEvent{State: "failed", Stage: "invalid-event"}
	}
}

func decodeEvent(payload []byte, value any) bool {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 || payload[0] != '{' {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	return decoder.Decode(value) == nil && decoder.Decode(new(any)) == io.EOF
}

func (p *Process) readEvent(frame Frame) bool {
	handlers := p.handlers
	switch frame.Type {
	case TypeUplinkTarget:
		var event UplinkTargetEvent
		if !decodeEvent(frame.Payload, &event) {
			return false
		}
		if !p.stopping.Load() && handlers.OnUplinkTarget != nil {
			handlers.OnUplinkTarget(event.TargetBitrateBps)
		}
	case TypeIntraRequest:
		var event IntraRequestEvent
		if !decodeEvent(frame.Payload, &event) {
			return false
		}
		if !p.stopping.Load() && handlers.OnIntraRequest != nil {
			handlers.OnIntraRequest(event.RawCount)
		}
	case TypeTokenWillExpire:
		if !decodeEvent(frame.Payload, &struct{}{}) {
			return false
		}
		if !p.stopping.Load() && handlers.OnTokenWillExpire != nil {
			handlers.OnTokenWillExpire()
		}
	case TypeStats:
		var event StatsEvent
		if !decodeEvent(frame.Payload, &event) {
			return false
		}
		video, audio := p.droppedVideo.Swap(0), p.droppedAudio.Swap(0)
		if !p.stopping.Load() && handlers.OnStats != nil {
			handlers.OnStats(event, video, audio)
		}
	case TypeError:
		var event ErrorEvent
		if !decodeEvent(frame.Payload, &event) {
			return false
		}
		if !p.stopping.Load() && handlers.OnError != nil {
			event.Stage = safeStage(event.Stage)
			handlers.OnError(event)
		}
	case TypeDiagnostic:
		// Diagnostics are evidence only: a malformed one is dropped, never fatal.
		var event DiagnosticEvent
		if decodeEvent(frame.Payload, &event) && event.valid() && !p.stopping.Load() && handlers.OnDiagnostic != nil {
			handlers.OnDiagnostic(event)
		}
	default:
		return false
	}
	return true
}

// The helper supplies numbers and a stage from the protocol vocabulary.
func safeStage(stage string) string {
	switch stage {
	case "join", "connection", "token-expired", "encryption", "stop", "sdk",
		"renew-token", "renew-token-result", "publish-state", "create-engine", "initialize",
		"enable-video", "media-engine", "enable-audio", "audio-profile", "audio-scenario",
		"audio-stereo", "create-audio-track", "external-video-source", "start-config",
		"duplicate-start", "video-frame", "audio-frame", "audio-timestamp", "renew-token-config",
		"publish-state-config", "stop-frame", "frame-type", "read-frame":
		return stage
	default:
		return "helper"
	}
}

func (p *Process) fail(event StateEvent) {
	if p.beginStop() {
		p.joinOnce.Do(func() {
			p.joined <- fmt.Errorf("Agora helper failed at %s (code %d)", event.Stage, event.ErrorCode)
		})
		if p.handlers.OnState != nil {
			p.handlers.OnState(event)
		}
	}
}

func (p *Process) beginStop() bool {
	if !p.stopping.CompareAndSwap(false, true) {
		return false
	}
	close(p.stop)
	return true
}

func (p *Process) Close() error {
	p.beginStop()
	<-p.done
	return p.closeErr
}

func (p *Process) finish(stdin io.Closer, stdout io.Closer, waited <-chan error,
	readerDone, writerDone <-chan struct{}, killFn func() error) {
	defer close(p.done)
	<-p.stop
	timer := time.NewTimer(stopTimeout)
	defer timer.Stop()
	var exitErr error
	for waited != nil || readerDone != nil || writerDone != nil {
		select {
		case exitErr = <-waited:
			waited = nil
		case <-readerDone:
			readerDone = nil
		case <-writerDone:
			writerDone = nil
		case <-timer.C:
			if waited != nil {
				_ = killFn()
				exitErr = <-waited
			}
			_ = stdin.Close()
			_ = stdout.Close()
			p.closeErr = errors.New("Agora helper did not stop cleanly")
			return
		}
	}
	_ = stdout.Close()
	if exitErr != nil {
		p.closeErr = errors.New("Agora helper exited unsuccessfully")
	}
}
