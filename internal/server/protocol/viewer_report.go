package protocol

import (
	"errors"
	"regexp"
	"time"
)

// ViewerReportFilenamePattern accepts the legacy Viewer archive name and the
// classified forms used by host-requested manual uploads.
var ViewerReportFilenamePattern = regexp.MustCompile(`^viewer-(?:auto-|manual-)?([0-9]{8}T[0-9]{6}\.[0-9]{9}(?:Z|\+0800))-r[1-9][0-9]{3}-[0-9]+\.json\.gz$`)

var viewerReportSavedAtPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}(?:Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])$`)

type SubscribeViewerReportMessage struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

type RequestViewerReportsMessage struct {
	Type      string `json:"type"`
	RequestID string `json:"requestId"`
}

type ViewerReportUploadFailedMessage struct {
	Type      string `json:"type"`
	RequestID string `json:"requestId"`
	Reason    string `json:"reason"`
}

func (SubscribeViewerReportMessage) isClientMessage()    {}
func (RequestViewerReportsMessage) isClientMessage()     {}
func (ViewerReportUploadFailedMessage) isClientMessage() {}

type ViewerReportRejectedMessage struct {
	Type         string `json:"type"`
	RequestID    string `json:"requestId"`
	Reason       string `json:"reason"`
	RetryAfterMs *Int   `json:"retryAfterMs,omitempty"`
}

type ViewerReportTarget struct {
	PeerID      string      `json:"peerId"`
	DisplayName DisplayName `json:"displayName"`
	Status      string      `json:"status"`
}

type ViewerReportStartedMessage struct {
	Type      string               `json:"type"`
	RequestID string               `json:"requestId"`
	Targets   []ViewerReportTarget `json:"targets"`
}

func (m ViewerReportStartedMessage) MarshalJSON() ([]byte, error) {
	type plain ViewerReportStartedMessage
	value := plain(m)
	if value.Targets == nil {
		value.Targets = []ViewerReportTarget{}
	}
	return marshalJSON(value)
}

type ViewerReportRequestMessage struct {
	Type        string `json:"type"`
	RequestID   string `json:"requestId"`
	UploadToken string `json:"uploadToken"`
}

type ViewerReportSavedMessage struct {
	Type        string      `json:"type"`
	RequestID   string      `json:"requestId"`
	PeerID      string      `json:"peerId"`
	DisplayName DisplayName `json:"displayName"`
	Filename    string      `json:"filename"`
	SavedAt     string      `json:"savedAt"`
}

type ViewerReportFailedMessage struct {
	Type        string      `json:"type"`
	RequestID   string      `json:"requestId"`
	PeerID      string      `json:"peerId"`
	DisplayName DisplayName `json:"displayName"`
	Reason      string      `json:"reason"`
}

func (ViewerReportRejectedMessage) isServerMessage() {}
func (ViewerReportStartedMessage) isServerMessage()  {}
func (ViewerReportRequestMessage) isServerMessage()  {}
func (ViewerReportSavedMessage) isServerMessage()    {}
func (ViewerReportFailedMessage) isServerMessage()   {}

func decodeSubscribeViewerReport(data []byte) (ClientMessage, error) {
	var message SubscribeViewerReportMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "status"); err != nil {
		return nil, err
	}
	if !enumOf(message.Status, "ready", "debug-disabled", "unsupported") {
		return nil, errors.New("invalid viewer report capability")
	}
	return message, nil
}

func decodeRequestViewerReports(data []byte) (ClientMessage, error) {
	var message RequestViewerReportsMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "requestId"); err != nil {
		return nil, err
	}
	if !ValidOpaqueID(message.RequestID) {
		return nil, errors.New("invalid viewer report requestId")
	}
	return message, nil
}

func decodeViewerReportUploadFailed(data []byte) (ClientMessage, error) {
	var message ViewerReportUploadFailedMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "requestId", "reason"); err != nil {
		return nil, err
	}
	if !ValidOpaqueID(message.RequestID) || !enumOf(message.Reason, "upload-failed", "timeout") {
		return nil, errors.New("invalid viewer report upload failure")
	}
	return message, nil
}

func decodeViewerReportRejected(data []byte) (ServerMessage, error) {
	var message ViewerReportRejectedMessage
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
	if !ValidOpaqueID(message.RequestID) || !enumOf(message.Reason, "cooldown", "unavailable") ||
		(message.RetryAfterMs != nil && !inRangeInt(*message.RetryAfterMs, 0, 60_000)) {
		return nil, errors.New("invalid viewer report rejection")
	}
	return message, nil
}

func (target *ViewerReportTarget) UnmarshalJSON(data []byte) error {
	type plain ViewerReportTarget
	var value plain
	present, err := decodeObject(data, &value)
	if err != nil {
		return err
	}
	if err = present.require("peerId", "displayName", "status"); err != nil {
		return err
	}
	if !ValidOpaqueID(value.PeerID) || !enumOf(value.Status, "waiting", "debug-disabled", "unsupported") {
		return errors.New("invalid viewer report target")
	}
	*target = ViewerReportTarget(value)
	return nil
}

func decodeViewerReportStarted(data []byte) (ServerMessage, error) {
	var message ViewerReportStartedMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "requestId", "targets"); err != nil {
		return nil, err
	}
	if !ValidOpaqueID(message.RequestID) || len(message.Targets) > MaxViewersPerRoomLimit {
		return nil, errors.New("invalid viewer report targets")
	}
	return message, nil
}

func decodeViewerReportRequest(data []byte) (ServerMessage, error) {
	var message ViewerReportRequestMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "requestId", "uploadToken"); err != nil {
		return nil, err
	}
	if _, _, valid := SessionTokenParts(message.UploadToken); !valid || !ValidOpaqueID(message.RequestID) {
		return nil, errors.New("invalid viewer report request")
	}
	return message, nil
}

func decodeViewerReportSaved(data []byte) (ServerMessage, error) {
	var message ViewerReportSavedMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "requestId", "peerId", "displayName", "filename", "savedAt"); err != nil {
		return nil, err
	}
	if !ValidOpaqueID(message.RequestID) || !ValidOpaqueID(message.PeerID) ||
		!ViewerReportFilenamePattern.MatchString(message.Filename) || !viewerReportSavedAtPattern.MatchString(message.SavedAt) {
		return nil, errors.New("invalid viewer report saved message")
	}
	if _, err := time.Parse(time.RFC3339Nano, message.SavedAt); err != nil {
		return nil, errors.New("invalid viewer report savedAt")
	}
	return message, nil
}

func decodeViewerReportFailed(data []byte) (ServerMessage, error) {
	var message ViewerReportFailedMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "requestId", "peerId", "displayName", "reason"); err != nil {
		return nil, err
	}
	if !ValidOpaqueID(message.RequestID) || !ValidOpaqueID(message.PeerID) ||
		!enumOf(message.Reason, "upload-failed", "timeout", "disconnected") {
		return nil, errors.New("invalid viewer report failure")
	}
	return message, nil
}
