package protocol

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// Debug screenshots compare a Host's source picture with each Viewer's
// decoded picture. Images travel over HTTP; these messages only coordinate.

const (
	MaxDebugScreenshotDimension = 16_384
	MaxDebugScreenshotBytes     = 12 << 20
)

var debugColorSpaceValuePattern = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

type SubscribeDebugScreenshotMessage struct {
	Type string `json:"type"`
}

type RequestDebugScreenshotMessage struct {
	Type      string `json:"type"`
	RequestID string `json:"requestId"`
}

// ViewerDebugScreenshotFailedMessage is a Viewer's report that it could not
// answer the current request.
type ViewerDebugScreenshotFailedMessage struct {
	Type      string `json:"type"`
	RequestID string `json:"requestId"`
	Reason    string `json:"reason"`
}

func (SubscribeDebugScreenshotMessage) isClientMessage()    {}
func (RequestDebugScreenshotMessage) isClientMessage()      {}
func (ViewerDebugScreenshotFailedMessage) isClientMessage() {}

type DebugScreenshotRejectedMessage struct {
	Type         string `json:"type"`
	RequestID    string `json:"requestId"`
	Reason       string `json:"reason"`
	RetryAfterMs *Int   `json:"retryAfterMs,omitempty"`
}

type DebugScreenshotTarget struct {
	PeerID      string      `json:"peerId"`
	DisplayName DisplayName `json:"displayName"`
	Supported   bool        `json:"supported"`
}

type DebugScreenshotStartedMessage struct {
	Type      string                  `json:"type"`
	RequestID string                  `json:"requestId"`
	Targets   []DebugScreenshotTarget `json:"targets"`
}

// MarshalJSON keeps an empty room as [] rather than null.
func (m DebugScreenshotStartedMessage) MarshalJSON() ([]byte, error) {
	type raw DebugScreenshotStartedMessage
	value := raw(m)
	if value.Targets == nil {
		value.Targets = []DebugScreenshotTarget{}
	}
	return marshalJSON(value)
}

type DebugScreenshotRequestMessage struct {
	Type        string `json:"type"`
	RequestID   string `json:"requestId"`
	UploadToken string `json:"uploadToken"`
}

// DebugScreenshotColorSpace carries the decoder's VideoColorSpace fields.
type DebugScreenshotColorSpace struct {
	Primaries string `json:"primaries,omitempty"`
	Transfer  string `json:"transfer,omitempty"`
	Matrix    string `json:"matrix,omitempty"`
	FullRange *bool  `json:"fullRange,omitempty"`
}

type DebugScreenshotReadyMessage struct {
	Type          string                     `json:"type"`
	RequestID     string                     `json:"requestId"`
	PeerID        string                     `json:"peerId"`
	DisplayName   DisplayName                `json:"displayName"`
	DownloadToken string                     `json:"downloadToken"`
	Bytes         Int                        `json:"bytes"`
	Width         Int                        `json:"width"`
	Height        Int                        `json:"height"`
	Codec         string                     `json:"codec,omitempty"`
	Route         string                     `json:"route,omitempty"`
	ColorSpace    *DebugScreenshotColorSpace `json:"colorSpace,omitempty"`
}

type DebugScreenshotFailedMessage struct {
	Type        string      `json:"type"`
	RequestID   string      `json:"requestId"`
	PeerID      string      `json:"peerId"`
	DisplayName DisplayName `json:"displayName"`
	Reason      string      `json:"reason"`
}

func (DebugScreenshotRejectedMessage) isServerMessage() {}
func (DebugScreenshotStartedMessage) isServerMessage()  {}
func (DebugScreenshotRequestMessage) isServerMessage()  {}
func (DebugScreenshotReadyMessage) isServerMessage()    {}
func (DebugScreenshotFailedMessage) isServerMessage()   {}

// SessionTokenParts splits a `<sessionID>.<nonce>` one-time HTTP credential.
func SessionTokenParts(token string) (sessionID, nonce string, valid bool) {
	sessionID, nonce, _ = strings.Cut(token, ".")
	return sessionID, nonce, len(sessionID) == 22 && len(nonce) == 22 &&
		ValidOpaqueID(sessionID) && ValidOpaqueID(nonce)
}

// ValidDebugScreenshotCodec accepts the Viewer's receive codec MIME type.
func ValidDebugScreenshotCodec(codec string) bool {
	return videoMimeTypePattern.MatchString(codec)
}

func ValidDebugScreenshotRoute(route string) bool {
	return enumOf(route, "p2p", "sfu", "agora")
}

// DecodeDebugScreenshotColorSpace validates the upload's color-space header.
func DecodeDebugScreenshotColorSpace(data []byte) (DebugScreenshotColorSpace, error) {
	var value DebugScreenshotColorSpace
	err := json.Unmarshal(data, &value)
	return value, err
}

func decodeRequestDebugScreenshot(data []byte) (ClientMessage, error) {
	var message RequestDebugScreenshotMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "requestId"); err != nil {
		return nil, err
	}
	if !ValidOpaqueID(message.RequestID) {
		return nil, errors.New("invalid screenshot requestId")
	}
	return message, nil
}

func decodeViewerDebugScreenshotFailed(data []byte) (ClientMessage, error) {
	var message ViewerDebugScreenshotFailedMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "requestId", "reason"); err != nil {
		return nil, err
	}
	if !ValidOpaqueID(message.RequestID) || !enumOf(message.Reason, "no-frame", "capture-failed", "upload-failed") {
		return nil, errors.New("invalid screenshot failure")
	}
	return message, nil
}

func decodeDebugScreenshotRejected(data []byte) (ServerMessage, error) {
	var message DebugScreenshotRejectedMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "requestId", "reason"); err != nil {
		return nil, err
	}
	if err = present.optional("retryAfterMs"); err != nil {
		return nil, err
	}
	if !ValidOpaqueID(message.RequestID) || !enumOf(message.Reason, "cooldown", "no-active-share", "busy") ||
		(message.RetryAfterMs != nil && !inRangeInt(*message.RetryAfterMs, 0, 60_000)) {
		return nil, errors.New("invalid screenshot rejection")
	}
	return message, nil
}

func (target *DebugScreenshotTarget) UnmarshalJSON(data []byte) error {
	type plain DebugScreenshotTarget
	var value plain
	present, err := decodeObject(data, &value)
	if err != nil {
		return err
	}
	if err = present.require("peerId", "displayName", "supported"); err != nil {
		return err
	}
	if !ValidOpaqueID(value.PeerID) {
		return errors.New("invalid screenshot target")
	}
	*target = DebugScreenshotTarget(value)
	return nil
}

func decodeDebugScreenshotStarted(data []byte) (ServerMessage, error) {
	var message DebugScreenshotStartedMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "requestId", "targets"); err != nil {
		return nil, err
	}
	if !ValidOpaqueID(message.RequestID) || len(message.Targets) > MaxViewersPerRoomLimit {
		return nil, errors.New("invalid screenshot targets")
	}
	return message, nil
}

func decodeDebugScreenshotRequest(data []byte) (ServerMessage, error) {
	var message DebugScreenshotRequestMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "requestId", "uploadToken"); err != nil {
		return nil, err
	}
	if _, _, valid := SessionTokenParts(message.UploadToken); !valid || !ValidOpaqueID(message.RequestID) {
		return nil, errors.New("invalid screenshot request")
	}
	return message, nil
}

func (colorSpace *DebugScreenshotColorSpace) UnmarshalJSON(data []byte) error {
	type plain DebugScreenshotColorSpace
	var value plain
	present, err := decodeObject(data, &value)
	if err != nil {
		return err
	}
	if err = present.optional("primaries", "transfer", "matrix", "fullRange"); err != nil {
		return err
	}
	if present == nil ||
		(present.has("primaries") && !debugColorSpaceValuePattern.MatchString(value.Primaries)) ||
		(present.has("transfer") && !debugColorSpaceValuePattern.MatchString(value.Transfer)) ||
		(present.has("matrix") && !debugColorSpaceValuePattern.MatchString(value.Matrix)) {
		return errors.New("invalid color space")
	}
	*colorSpace = DebugScreenshotColorSpace(value)
	return nil
}

func decodeDebugScreenshotReady(data []byte) (ServerMessage, error) {
	var message DebugScreenshotReadyMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "requestId", "peerId", "displayName", "downloadToken", "bytes", "width", "height"); err != nil {
		return nil, err
	}
	if err = present.optional("codec", "route", "colorSpace"); err != nil {
		return nil, err
	}
	_, _, validToken := SessionTokenParts(message.DownloadToken)
	if !validToken || !ValidOpaqueID(message.RequestID) || !ValidOpaqueID(message.PeerID) ||
		!inRangeInt(message.Bytes, 1, MaxDebugScreenshotBytes) ||
		!inRangeInt(message.Width, 1, MaxDebugScreenshotDimension) || !inRangeInt(message.Height, 1, MaxDebugScreenshotDimension) ||
		(present.has("codec") && !ValidDebugScreenshotCodec(message.Codec)) ||
		(present.has("route") && !ValidDebugScreenshotRoute(message.Route)) {
		return nil, errors.New("invalid screenshot ready message")
	}
	return message, nil
}

func decodeDebugScreenshotFailed(data []byte) (ServerMessage, error) {
	var message DebugScreenshotFailedMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "requestId", "peerId", "displayName", "reason"); err != nil {
		return nil, err
	}
	if !ValidOpaqueID(message.RequestID) || !ValidOpaqueID(message.PeerID) ||
		!enumOf(message.Reason, "no-frame", "capture-failed", "upload-failed", "disconnected") {
		return nil, errors.New("invalid screenshot failure")
	}
	return message, nil
}
