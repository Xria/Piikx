package protocol

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// Debug screenshots compare a Host's source picture with each Viewer's
// decoded picture. Images travel over HTTP; these messages only coordinate.
// A clip round records each Viewer's presented picture for a few seconds and
// sends it to the Host over a temporary direct data channel; the server only
// relays that connection's SDP and ICE candidates.

const (
	MaxDebugScreenshotDimension = 16_384
	MaxDebugScreenshotBytes     = 12 << 20
	MaxDebugClipSeconds         = 15
)

var debugColorSpaceValuePattern = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// SubscribeDebugScreenshotMessage opts a Viewer in; Clip also accepts clip
// rounds, so pages without a recorder never receive a clip request.
type SubscribeDebugScreenshotMessage struct {
	Type string `json:"type"`
	Clip bool   `json:"clip,omitempty"`
}

// RequestDebugScreenshotMessage starts a screenshot round, or a clip round of
// ClipSeconds when present.
type RequestDebugScreenshotMessage struct {
	Type        string `json:"type"`
	RequestID   string `json:"requestId"`
	ClipSeconds *Int   `json:"clipSeconds,omitempty"`
}

// ViewerDebugScreenshotFailedMessage is a Viewer's report that it could not
// answer the current request.
type ViewerDebugScreenshotFailedMessage struct {
	Type      string `json:"type"`
	RequestID string `json:"requestId"`
	Reason    string `json:"reason"`
}

// DebugClipSignalMessage carries one SDP description or ICE candidate of a
// clip transfer connection. The Host names the target Viewer in PeerID; the
// server names the source Viewer in PeerID when forwarding to the Host.
type DebugClipSignalMessage struct {
	Type        string              `json:"type"`
	RequestID   string              `json:"requestId"`
	PeerID      string              `json:"peerId,omitempty"`
	Description *SessionDescription `json:"description,omitempty"`
	Candidate   *IceCandidate       `json:"candidate,omitempty"`
}

func (SubscribeDebugScreenshotMessage) isClientMessage()    {}
func (RequestDebugScreenshotMessage) isClientMessage()      {}
func (ViewerDebugScreenshotFailedMessage) isClientMessage() {}
func (DebugClipSignalMessage) isClientMessage()             {}
func (DebugClipSignalMessage) isServerMessage()             {}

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

type DebugClipRequestMessage struct {
	Type      string `json:"type"`
	RequestID string `json:"requestId"`
	Seconds   Int    `json:"seconds"`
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
func (DebugClipRequestMessage) isServerMessage()        {}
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

// validViewerDebugScreenshotFailure lists the reasons a Viewer may report.
// unsupported and p2p-failed belong to clip rounds.
func validViewerDebugScreenshotFailure(reason string) bool {
	return enumOf(reason, "no-frame", "capture-failed", "upload-failed", "unsupported", "p2p-failed")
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

func decodeSubscribeDebugScreenshot(data []byte) (ClientMessage, error) {
	var message SubscribeDebugScreenshotMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type"); err != nil {
		return nil, err
	}
	if err = present.optional("clip"); err != nil {
		return nil, err
	}
	if present.has("clip") && !message.Clip {
		return nil, errors.New("invalid screenshot subscription")
	}
	return message, nil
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
	if err = present.optional("clipSeconds"); err != nil {
		return nil, err
	}
	if !ValidOpaqueID(message.RequestID) ||
		(message.ClipSeconds != nil && !inRangeInt(*message.ClipSeconds, 1, MaxDebugClipSeconds)) {
		return nil, errors.New("invalid screenshot request")
	}
	return message, nil
}

// decodeDebugClipSignal serves both directions. The signaling server checks
// which side must name a peer.
func decodeDebugClipSignal(data []byte) (DebugClipSignalMessage, error) {
	var message DebugClipSignalMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return message, err
	}
	if err = present.require("type", "requestId"); err != nil {
		return message, err
	}
	if err = present.optional("peerId", "description", "candidate"); err != nil {
		return message, err
	}
	if !ValidOpaqueID(message.RequestID) || (present.has("peerId") && !ValidOpaqueID(message.PeerID)) ||
		(message.Description == nil) == (message.Candidate == nil) {
		return message, errors.New("invalid clip signal")
	}
	return message, nil
}

func decodeDebugClipRequest(data []byte) (ServerMessage, error) {
	var message DebugClipRequestMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "requestId", "seconds"); err != nil {
		return nil, err
	}
	if !ValidOpaqueID(message.RequestID) || !inRangeInt(message.Seconds, 1, MaxDebugClipSeconds) {
		return nil, errors.New("invalid clip request")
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
	if !ValidOpaqueID(message.RequestID) || !validViewerDebugScreenshotFailure(message.Reason) {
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
		(!validViewerDebugScreenshotFailure(message.Reason) && message.Reason != "disconnected") {
		return nil, errors.New("invalid screenshot failure")
	}
	return message, nil
}
