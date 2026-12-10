package protocol

import "errors"

type VideoReceiveFailure string

const (
	AV1Rejected   VideoReceiveFailure = "AV1_REJECTED"
	VideoRejected VideoReceiveFailure = "VIDEO_REJECTED"
)

func (f VideoReceiveFailure) valid() bool {
	return f == AV1Rejected || f == VideoRejected
}

type ViewerReceiveFailureMessage struct {
	Type            string              `json:"type"`
	ShareGeneration string              `json:"shareGeneration"`
	Failure         VideoReceiveFailure `json:"failure"`
}

func (ViewerReceiveFailureMessage) isClientMessage() {}

func decodeViewerReceiveFailure(data []byte) (ClientMessage, error) {
	var message ViewerReceiveFailureMessage
	present, err := decodeObject(data, &message)
	if err != nil {
		return nil, err
	}
	if err := present.require("type", "shareGeneration", "failure"); err != nil {
		return nil, err
	}
	if !ValidOpaqueID(message.ShareGeneration) {
		return nil, errors.New("invalid share generation")
	}
	if !message.Failure.valid() {
		return nil, errors.New("invalid viewer receive failure")
	}
	return message, nil
}
