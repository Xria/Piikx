package protocol

import (
	"errors"
	"regexp"
)

// Debug report archives are classified by role and trigger:
// <role>-<mode>-<UTC+8 stamp>-r<room>-<suffix>.json.gz.
var DebugReportFilenamePattern = regexp.MustCompile(
	`^(host|viewer)-(auto|manual)-([0-9]{8}T[0-9]{6}\.[0-9]{9}(?:Z|\+0800))-r[1-9][0-9]{3}-[0-9]+\.json\.gz$`)

// Debug report roles and upload modes.
const (
	DebugReportRoleHost   = "host"
	DebugReportRoleViewer = "viewer"
	DebugReportModeAuto   = "auto"
	DebugReportModeManual = "manual"
)

// RequestDebugReportUploadMessage asks the Server for one single-use upload
// credential. An absent manual means the periodic automatic upload.
type RequestDebugReportUploadMessage struct {
	Type   string `json:"type"`
	Manual bool   `json:"manual,omitempty"`
}

// DebugReportUploadMessage is the single-use upload credential. The Server
// decides the archive role and mode; clients never choose the destination.
type DebugReportUploadMessage struct {
	Type        string `json:"type"`
	UploadToken string `json:"uploadToken"`
	Role        string `json:"role"`
	Manual      bool   `json:"manual"`
}

func (RequestDebugReportUploadMessage) isClientMessage() {}
func (DebugReportUploadMessage) isServerMessage()        {}

func decodeRequestDebugReportUpload(data []byte) (ClientMessage, error) {
	var message RequestDebugReportUploadMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type"); err != nil {
		return nil, err
	}
	return message, nil
}

func decodeDebugReportUpload(data []byte) (ServerMessage, error) {
	var message DebugReportUploadMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err = present.require("type", "uploadToken", "role", "manual"); err != nil {
		return nil, err
	}
	if _, _, valid := SessionTokenParts(message.UploadToken); !valid {
		return nil, errors.New("invalid debug report upload credential")
	}
	if !enumOf(message.Role, DebugReportRoleHost, DebugReportRoleViewer) {
		return nil, errors.New("invalid debug report role")
	}
	return message, nil
}
