package nativeagora

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"strings"
)

const (
	Version           = 1
	headerSize        = 8
	maxVideoPayload   = 8 * 1024 * 1024
	maxControlPayload = 65_536
	videoPrefix       = 20
	audioPrefix       = 8
	audio10ms         = 1920

	TypeStart           = 0x01
	TypeVideoFrame      = 0x02
	TypeAudioPCM        = 0x03
	TypeRenewToken      = 0x04
	TypeSetPublishState = 0x05
	TypeStop            = 0x06
	TypeState           = 0x81
	TypeUplinkTarget    = 0x82
	TypeIntraRequest    = 0x83
	TypeTokenWillExpire = 0x84
	TypeStats           = 0x85
	TypeError           = 0x86
	TypeDiagnostic      = 0x87

	FlagKeyFrame = 1
)

var (
	appIDPattern    = regexp.MustCompile("^[0-9a-fA-F]{32}$")
	channelPattern  = regexp.MustCompile("^[A-Za-z0-9_!#$%&()+/:;<=.?@\\[\\]^{}|~ -]{1,64}$")
	secretPattern   = regexp.MustCompile("^[0-9a-fA-F]{48}$")
	nalTypesPattern = regexp.MustCompile(`^(?:[0-9]{1,2}(?:,[0-9]{1,2}){0,11})?$`)
	errFrame        = errors.New("invalid Agora helper frame")
)

type StartConfig struct {
	AppID             string `json:"appId"`
	Channel           string `json:"channel"`
	UID               uint32 `json:"uid"`
	Token             string `json:"token"`
	EncryptionSecret  string `json:"encryptionSecret"`
	EncryptionSalt    string `json:"encryptionSalt"`
	TargetBitrateKbps int    `json:"targetBitrateKbps"`
	Width             uint32 `json:"width"`
	Height            uint32 `json:"height"`
	FPS               uint32 `json:"fps"`
	Audio             bool   `json:"audio"`
	AudioBitrate      uint32 `json:"audioBitrate"`
	Paused            bool   `json:"paused"`
}

func (config *StartConfig) Validate() error {
	if !appIDPattern.MatchString(config.AppID) || !channelPattern.MatchString(config.Channel) ||
		config.UID == 0 || !validToken(config.Token) || !secretPattern.MatchString(config.EncryptionSecret) ||
		len(config.EncryptionSalt) != 44 || strings.ContainsAny(config.EncryptionSalt, "\r\n") {
		return errors.New("invalid Agora start configuration")
	}
	var salt [33]byte
	n, err := base64.StdEncoding.Strict().Decode(salt[:], []byte(config.EncryptionSalt))
	clear(salt[:])
	if err != nil || n != 32 {
		return errors.New("invalid Agora start configuration")
	}
	config.TargetBitrateKbps = ClampTargetBitrateKbps(config.TargetBitrateKbps)
	return nil
}

func ClampTargetBitrateKbps(kbps int) int { return max(100, min(kbps, 50_000)) }

func validToken(token string) bool {
	return len(token) > 0 && len(token) <= 2048 && !strings.ContainsRune(token, 0)
}

type StateEvent struct {
	State     string `json:"state"`
	Reason    int    `json:"reason"`
	ErrorCode int    `json:"errorCode"`
	Stage     string `json:"stage"`
}

type UplinkTargetEvent struct {
	TargetBitrateBps uint32 `json:"targetBitrateBps"`
}

type IntraRequestEvent struct {
	RawCount uint64 `json:"rawCount"`
}

type StatsEvent struct {
	WindowMs           int64   `json:"windowMs"`
	PushedVideoFrames  uint64  `json:"pushedVideoFrames"`
	PushedVideoBytes   uint64  `json:"pushedVideoBytes"`
	PushedVideoKbps    float64 `json:"pushedVideoKbps"`
	PushedFPS          float64 `json:"pushedFps"`
	PushVideoFailures  uint64  `json:"pushVideoFailures"`
	SkippedDeltaFrames uint64  `json:"skippedDeltaFrames"`
	PushedAudioFrames  uint64  `json:"pushedAudioFrames"`
	PushAudioFailures  uint64  `json:"pushAudioFailures"`
	TxVideoKBitRate    int     `json:"txVideoKBitRate"`
	TxAudioKBitRate    int     `json:"txAudioKBitRate"`
	TxPacketLossRate   int     `json:"txPacketLossRate"`
	LastmileDelay      int     `json:"lastmileDelay"`
	GatewayRtt         int     `json:"gatewayRtt"`
	TargetBitrateBps   uint32  `json:"targetBitrateBps"`
	IntraRequests      uint64  `json:"intraRequests"`
	IntraForwarded     uint64  `json:"intraForwarded"`
	Published          bool    `json:"published"`
	Paused             bool    `json:"paused"`
	Width              uint32  `json:"width"`
	Height             uint32  `json:"height"`
}

type ErrorEvent struct {
	Stage string `json:"stage"`
	Code  int    `json:"code"`
}

// DiagnosticEvent is helper evidence for the App log only: SDK publish
// states, the first pushed picture and whether the SDK file log is on. It
// carries an event name from a fixed vocabulary and numbers, never a channel
// name or uid.
type DiagnosticEvent struct {
	Event      string `json:"event"`
	Source     *int64 `json:"source,omitempty"`
	OldState   *int64 `json:"oldState,omitempty"`
	NewState   *int64 `json:"newState,omitempty"`
	State      *int64 `json:"state,omitempty"`
	Reason     *int64 `json:"reason,omitempty"`
	ElapsedMs  *int64 `json:"elapsedMs,omitempty"`
	Bytes      *int64 `json:"bytes,omitempty"`
	KeyFrame   *int64 `json:"keyFrame,omitempty"`
	Code       *int64 `json:"code,omitempty"`
	DurationUs *int64 `json:"durationUs,omitempty"`
	Width      *int64 `json:"width,omitempty"`
	Height     *int64 `json:"height,omitempty"`
	FPS        *int64 `json:"fps,omitempty"`
	Enabled    *int64 `json:"enabled,omitempty"`
	NALTypes   string `json:"nalTypes,omitempty"`
}

func (event DiagnosticEvent) valid() bool {
	switch event.Event {
	case "video-publish-state", "audio-publish-state", "local-video-state", "first-local-video-frame-published",
		"first-local-audio-frame-published", "first-video-push", "sdk-log":
		return nalTypesPattern.MatchString(event.NALTypes)
	default:
		return false
	}
}

// LogValue keeps only the fields the helper sent.
func (event DiagnosticEvent) LogValue() slog.Value {
	attrs := []slog.Attr{slog.String("event", event.Event)}
	for _, field := range []struct {
		name  string
		value *int64
	}{
		{"source", event.Source}, {"oldState", event.OldState}, {"newState", event.NewState},
		{"state", event.State}, {"reason", event.Reason}, {"elapsedMs", event.ElapsedMs},
		{"bytes", event.Bytes}, {"keyFrame", event.KeyFrame}, {"code", event.Code},
		{"durationUs", event.DurationUs}, {"width", event.Width}, {"height", event.Height},
		{"fps", event.FPS}, {"enabled", event.Enabled},
	} {
		if field.value != nil {
			attrs = append(attrs, slog.Int64(field.name, *field.value))
		}
	}
	if event.NALTypes != "" {
		attrs = append(attrs, slog.String("nalTypes", event.NALTypes))
	}
	return slog.GroupValue(attrs...)
}

type Frame struct {
	Type    byte
	Flags   uint16
	Payload []byte
}

func validHeader(kind byte, flags uint16, length uint32) bool {
	switch kind {
	case TypeVideoFrame:
		return flags&^FlagKeyFrame == 0 && length <= maxVideoPayload
	case TypeStart, TypeAudioPCM, TypeRenewToken, TypeSetPublishState, TypeStop,
		TypeState, TypeUplinkTarget, TypeIntraRequest, TypeTokenWillExpire, TypeStats, TypeError, TypeDiagnostic:
		return flags == 0 && length <= maxControlPayload
	default:
		return false
	}
}

func WriteFrame(w io.Writer, frame Frame) error {
	if len(frame.Payload) > maxVideoPayload || !validHeader(frame.Type, frame.Flags, uint32(len(frame.Payload))) {
		return errFrame
	}
	header := [headerSize]byte{Version, frame.Type}
	binary.LittleEndian.PutUint16(header[2:4], frame.Flags)
	binary.LittleEndian.PutUint32(header[4:], uint32(len(frame.Payload)))
	if err := writeBytes(w, header[:]); err != nil {
		return err
	}
	return writeBytes(w, frame.Payload)
}

func writeBytes(w io.Writer, bytes []byte) error {
	if len(bytes) == 0 {
		return nil
	}
	n, err := w.Write(bytes)
	if n != len(bytes) && err == nil {
		return io.ErrShortWrite
	}
	return err
}

func ReadFrame(r io.Reader) (Frame, error) {
	var header [headerSize]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return Frame{}, err
	}
	kind, flags, length := header[1], binary.LittleEndian.Uint16(header[2:4]), binary.LittleEndian.Uint32(header[4:])
	if header[0] != Version || !validHeader(kind, flags, length) {
		return Frame{}, errFrame
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		if kind == TypeStart || kind == TypeRenewToken {
			clear(payload)
		}
		return Frame{}, err
	}
	return Frame{Type: kind, Flags: flags, Payload: payload}, nil
}

func EncodeVideoPayload(captureTimeMs int64, width, height, fps uint32, annexB []byte) ([]byte, error) {
	if len(annexB) == 0 || len(annexB) > maxVideoPayload-videoPrefix {
		return nil, errors.New("invalid Agora video payload")
	}
	payload := make([]byte, videoPrefix+len(annexB))
	binary.LittleEndian.PutUint64(payload[:8], uint64(captureTimeMs))
	binary.LittleEndian.PutUint32(payload[8:12], width)
	binary.LittleEndian.PutUint32(payload[12:16], height)
	binary.LittleEndian.PutUint32(payload[16:20], fps)
	copy(payload[videoPrefix:], annexB)
	return payload, nil
}

func EncodeAudioPayload(renderTimeMs int64, pcm []byte) ([]byte, error) {
	if len(pcm) != audio10ms && len(pcm) != 2*audio10ms {
		return nil, errors.New("invalid Agora audio payload")
	}
	payload := make([]byte, audioPrefix+len(pcm))
	binary.LittleEndian.PutUint64(payload[:8], uint64(renderTimeMs))
	copy(payload[audioPrefix:], pcm)
	return payload, nil
}
