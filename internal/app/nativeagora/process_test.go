package nativeagora

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func startFake(t *testing.T, config StartConfig, handlers Handlers,
	helper func(io.Reader, io.Writer) error) (*Process, error) {
	t.Helper()
	input, stdin := io.Pipe()
	stdout, output := io.Pipe()
	finished := make(chan error, 1)
	go func() {
		defer output.Close()
		defer input.Close()
		finished <- helper(input, output)
	}()
	kill := func() error {
		_ = input.Close()
		return output.Close()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	process, err := startPipes(ctx, stdin, stdout, func() error { return <-finished }, kill, config, handlers)
	if process != nil {
		t.Cleanup(func() { _ = process.Close() })
	}
	return process, err
}

func emitEvent(w io.Writer, kind byte, json string) error {
	return WriteFrame(w, Frame{Type: kind, Payload: []byte(json)})
}

func readConfig(r io.Reader) (StartConfig, error) {
	var config StartConfig
	frame, err := ReadFrame(r)
	if err == nil && (frame.Type != TypeStart || json.Unmarshal(frame.Payload, &config) != nil) {
		err = errors.New("missing start")
	}
	return config, err
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for fake helper")
		var zero T
		return zero
	}
}

func TestProcessPipesAndBackpressure(t *testing.T) {
	config := testConfig()
	blocked, drain := make(chan struct{}), make(chan struct{})
	expiring := make(chan struct{}, 1)
	uplink, intra := make(chan uint32, 1), make(chan uint64, 1)
	stats := make(chan [2]uint64, 2)
	checked := make(chan error, 1)
	var idrs atomic.Int32
	process, err := startFake(t, config, Handlers{
		OnKeyframeNeeded:  func() { idrs.Add(1) },
		OnTokenWillExpire: func() { expiring <- struct{}{} },
		OnUplinkTarget:    func(target uint32) { uplink <- target },
		OnIntraRequest:    func(count uint64) { intra <- count },
		OnStats: func(s StatsEvent, video, audio uint64) {
			if s.PushedFPS != 29.5 || s.TxVideoKBitRate != 6600 {
				t.Errorf("incorrect stats: fps=%g, tx=%d", s.PushedFPS, s.TxVideoKBitRate)
			}
			stats <- [2]uint64{video, audio}
		},
	}, func(r io.Reader, w io.Writer) error {
		start, err := readConfig(r)
		if err != nil || start.Token != config.Token || start.Channel != config.Channel || start.UID != config.UID {
			return errors.New("start payload mismatch")
		}
		if err := emitEvent(w, TypeState, `{"state":"joined","reason":0,"errorCode":0,"stage":"join"}`); err != nil {
			return err
		}

		// Keep exactly one writer blocked mid-frame while filling both queues.
		var header [headerSize]byte
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return err
		}
		close(blocked)
		<-drain
		body := make([]byte, binary.LittleEndian.Uint32(header[4:]))
		if _, err := io.ReadFull(r, body); err != nil || header[1] != TypeVideoFrame ||
			binary.LittleEndian.Uint64(body) != 1 || !bytes.Equal(body[videoPrefix:], []byte{0x65}) {
			return errors.New("first video payload mismatch")
		}

		for _, want := range []struct {
			kind byte
			json string
		}{
			{TypeRenewToken, `{"token":"renewed-token"}`},
			{TypeSetPublishState, `{"paused":true,"published":false}`},
		} {
			frame, err := ReadFrame(r)
			if err != nil || frame.Type != want.kind || string(frame.Payload) != want.json {
				return fmt.Errorf("prioritized control %x did not match", want.kind)
			}
		}

		var videoTimes, audioTimes []int64
		for range videoQueueSize + audioQueueSize {
			frame, err := ReadFrame(r)
			if err != nil {
				return err
			}
			at := int64(binary.LittleEndian.Uint64(frame.Payload))
			switch frame.Type {
			case TypeVideoFrame:
				videoTimes = append(videoTimes, at)
				if at == 100 && (frame.Flags != FlagKeyFrame || frame.Payload[videoPrefix] != 0x65) {
					return errors.New("replacement keyframe was not copied")
				}
			case TypeAudioPCM:
				audioTimes = append(audioTimes, at)
				if frame.Payload[audioPrefix] != 0x7f {
					return errors.New("PCM was not copied")
				}
			default:
				return errors.New("unexpected queued frame")
			}
		}
		if len(videoTimes) != videoQueueSize || videoTimes[0] != 3 || videoTimes[videoQueueSize-1] != 100 ||
			len(audioTimes) != audioQueueSize || audioTimes[0] != 1 || audioTimes[audioQueueSize-1] != 16 {
			return fmt.Errorf("incorrect queue order: %v %v", videoTimes, audioTimes)
		}
		checked <- nil
		for _, event := range []struct {
			kind byte
			json string
		}{
			{TypeUplinkTarget, `{"targetBitrateBps":6500000}`},
			{TypeIntraRequest, `{"rawCount":7}`},
			{TypeTokenWillExpire, "{}"},
			{TypeStats, `{"pushedFps":29.5,"txVideoKBitRate":6600}`},
			{TypeStats, `{"pushedFps":29.5,"txVideoKBitRate":6600}`},
		} {
			if err := emitEvent(w, event.kind, event.json); err != nil {
				return err
			}
		}
		stop, err := ReadFrame(r)
		if err != nil || stop.Type != TypeStop || len(stop.Payload) != 0 {
			return errors.New("expected empty stop")
		}
		return emitEvent(w, TypeState, `{"state":"stopped","stage":"stop"}`)
	})
	if err != nil {
		t.Fatal(err)
	}

	data := []byte{0x65}
	process.SendVideo(data, true, 1, 1920, 1080, 60)
	receive(t, blocked)
	for at := int64(2); at < 12; at++ {
		process.SendVideo(data, false, at, 1920, 1080, 60)
	}
	process.SendVideo(data, true, 100, 1920, 1080, 60)
	data[0] = 0
	pcm := make([]byte, audio10ms)
	pcm[0] = 0x7f
	process.SendAudio(pcm[:audio10ms-1], -1)
	for at := range int64(audioQueueSize + 1) {
		process.SendAudio(pcm, at)
	}
	pcm[0] = 0
	if err := process.RenewToken("renewed-token"); err != nil {
		t.Fatal(err)
	}
	if err := process.SetPublishState(true, false); err != nil {
		t.Fatal(err)
	}
	close(drain)
	if err := receive(t, checked); err != nil {
		t.Fatal(err)
	}
	if idrs.Load() != 1 || receive(t, uplink) != 6500000 || receive(t, intra) != 7 {
		t.Fatal("callback coalescing or values incorrect")
	}
	receive(t, expiring)
	if first, second := receive(t, stats), receive(t, stats); first != [2]uint64{3, 1} || second != [2]uint64{} {
		t.Fatalf("drop counters = %v then %v", first, second)
	}
	for range 2 {
		if err := process.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProcessUnexpectedEOF(t *testing.T) {
	states := make(chan StateEvent, 4)
	exit := make(chan struct{})
	process, err := startFake(t, testConfig(), Handlers{OnState: func(event StateEvent) { states <- event }},
		func(r io.Reader, w io.Writer) error {
			if _, err := readConfig(r); err != nil {
				return err
			}
			if err := emitEvent(w, TypeState, `{"state":"joined","stage":"join"}`); err != nil {
				return err
			}
			<-exit
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	close(exit)
	if first, last := receive(t, states), receive(t, states); first.State != "joined" || last.State != "failed" || last.Stage != "eof" {
		t.Fatalf("states = %+v, %+v", first, last)
	}
	if err := process.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case extra := <-states:
		t.Fatalf("unexpected state: %+v", extra)
	default:
	}
}

func TestProcessDiagnosticsAreEvidenceOnly(t *testing.T) {
	states := make(chan StateEvent, 4)
	diagnostics := make(chan DiagnosticEvent, 4)
	process, err := startFake(t, testConfig(), Handlers{
		OnState:      func(event StateEvent) { states <- event },
		OnDiagnostic: func(event DiagnosticEvent) { diagnostics <- event },
	}, func(r io.Reader, w io.Writer) error {
		if _, err := readConfig(r); err != nil {
			return err
		}
		for _, event := range []struct {
			kind byte
			json string
		}{
			{TypeState, `{"state":"joined","stage":"join"}`},
			{TypeDiagnostic, `{"event":"video-publish-state","source":10,"oldState":2,"newState":3,"elapsedMs":40}`},
			{TypeDiagnostic, `{"event":"video-publish-state","channel":"private-channel"}`},
			{TypeDiagnostic, `{"event":"uid-8675309","code":1}`},
			{TypeDiagnostic, `{"event":"first-video-push","bytes":125,"keyFrame":1,"code":0,"nalTypes":"7,8,x"}`},
			{TypeDiagnostic, `{"event":"first-video-push","bytes":125,"keyFrame":1,"code":0,"durationUs":350,"nalTypes":"7,8,5"}`},
		} {
			if err := emitEvent(w, event.kind, event.json); err != nil {
				return err
			}
		}
		if stop, err := ReadFrame(r); err != nil || stop.Type != TypeStop {
			return errors.New("expected stop")
		}
		if err := emitEvent(w, TypeDiagnostic, `{"event":"sdk-log","enabled":1}`); err != nil {
			return err
		}
		return emitEvent(w, TypeState, `{"state":"stopped","stage":"stop"}`)
	})
	if err != nil {
		t.Fatal(err)
	}
	if state := receive(t, states); state.State != "joined" {
		t.Fatalf("state = %+v", state)
	}
	first, second := receive(t, diagnostics), receive(t, diagnostics)
	if first.Event != "video-publish-state" || *first.Source != 10 || *first.NewState != 3 || first.Bytes != nil ||
		second.Event != "first-video-push" || *second.DurationUs != 350 || second.NALTypes != "7,8,5" {
		t.Fatalf("diagnostics = %+v, %+v", first, second)
	}
	if err := process.Close(); err != nil {
		t.Fatal(err)
	}
	if state := receive(t, states); state.State != "stopped" {
		t.Fatalf("diagnostics changed the publication state: %+v", state)
	}
	select {
	case extra := <-diagnostics:
		t.Fatalf("unexpected diagnostic while stopping: %+v", extra)
	default:
	}
}

func TestDiagnosticLogValueKeepsSentFields(t *testing.T) {
	code, key := int64(-2), int64(1)
	value := DiagnosticEvent{Event: "first-video-push", Code: &code, KeyFrame: &key, NALTypes: "9,7,8,5"}.LogValue()
	var fields []string
	for _, attr := range value.Group() {
		fields = append(fields, attr.String())
	}
	if got := strings.Join(fields, " "); got != "event=first-video-push keyFrame=1 code=-2 nalTypes=9,7,8,5" {
		t.Fatalf("log value = %q", got)
	}
}

func TestProcessJoinFailureSanitizesCredentials(t *testing.T) {
	config := testConfig()
	states := make(chan StateEvent, 2)
	_, err := startFake(t, config, Handlers{OnState: func(event StateEvent) { states <- event }},
		func(r io.Reader, w io.Writer) error {
			if _, err := readConfig(r); err != nil {
				return err
			}
			details := strings.Join([]string{config.Token, config.Channel, config.EncryptionSecret, config.EncryptionSalt, "8675309"}, " ")
			data, _ := json.Marshal(StateEvent{State: "failed", Stage: details, ErrorCode: -6})
			if err := WriteFrame(w, Frame{Type: TypeState, Payload: data}); err != nil {
				return err
			}
			_, err := ReadFrame(r)
			return err
		})
	if err == nil || err.Error() != "Agora helper failed at helper (code -6)" {
		t.Fatal("join failure diagnostics were not sanitized")
	}
	if state := receive(t, states); state.Stage != "helper" || state.ErrorCode != -6 {
		t.Fatal("terminal state diagnostics were not sanitized")
	}
}
