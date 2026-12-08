package nativecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/TNTcraftHIM/Piik/internal/app/nativeagora"
	"github.com/TNTcraftHIM/Piik/internal/app/nativecapture"
	"github.com/TNTcraftHIM/Piik/internal/app/nativehost"
	"github.com/pion/webrtc/v4"
)

func (session *Session) handleAgoraPublication(ctx context.Context, envelope requestEnvelope, payload []byte, complete func(any, error)) (any, error) {
	var identity publicationIdentity
	if err := json.Unmarshal(payload, &identity); err != nil ||
		!validIdentities(identity.ShareID, identity.PublicationGeneration, identity.ConnectionID) {
		return nil, protocolViolation("native Agora publication identity is invalid")
	}
	host := session.current(identity.ShareID)
	generation, connectionID := identity.PublicationGeneration, identity.ConnectionID
	result := publicationResponse{ShareID: identity.ShareID, PublicationGeneration: generation, ConnectionID: connectionID}
	missing := errors.New("native share does not exist")
	switch envelope.Type {
	case "prepare-agora-publication":
		var request prepareAgoraPublicationRequest
		if err := decodeStrict(payload, &request); err != nil || !validUploadLimit(request.MaxVideoBitratePerEdge) {
			return nil, protocolViolation("native Agora start configuration is invalid")
		}
		agora := request.Agora
		config := nativeagora.StartConfig{AppID: agora.AppID, Channel: agora.Channel, UID: agora.UID, Token: agora.Token,
			EncryptionSecret: agora.Encryption.Secret, EncryptionSalt: agora.Encryption.Salt}
		if agora.Codec != "h264" || agora.Encryption.Mode != "aes-128-gcm2" || agora.PublisherUID != agora.UID ||
			(agora.AudienceLevel != 1 && agora.AudienceLevel != 2) || !validAgoraBitrate(request.MaxBitrate) ||
			request.Paused == nil || config.Validate() != nil {
			return nil, protocolViolation("native Agora start configuration is invalid")
		}
		if host == nil {
			return nil, missing
		}
		prepare, err := host.BeginAgoraPublication(ctx, generation, connectionID, nativehost.AgoraPublicationConfig{
			AppID: config.AppID, Channel: config.Channel, UID: config.UID, Token: config.Token,
			EncryptionSecret: config.EncryptionSecret, EncryptionSalt: config.EncryptionSalt,
			MaxBitrate: request.MaxBitrate, Paused: *request.Paused,
			MaxVideoBitratePerEdge: request.MaxVideoBitratePerEdge,
		})
		if err != nil {
			return nil, err
		}
		go func() {
			media, err := prepare()
			if err == nil && session.current(identity.ShareID) != host {
				err = errors.New("native share stopped during Agora join")
			}
			var value any
			if err != nil {
				value = operationFailure(envelope, err)
			} else {
				result.responseEnvelope, result.Media = response(envelope, "agora-publication-ready"), media
				value = result
			}
			complete(value, err)
			session.emit(value)
		}()
		return nil, nil
	case "renew-agora-token":
		var request renewAgoraTokenRequest
		if err := decodeStrict(payload, &request); err != nil || len(request.Token) == 0 ||
			len(request.Token) > 2048 || strings.ContainsRune(request.Token, 0) {
			return nil, protocolViolation("native Agora renewal request is invalid")
		}
		if host == nil {
			return nil, missing
		}
		return response(envelope, "agora-token-renewed"), host.RenewAgoraToken(generation, connectionID, request.Token)
	case "update-agora-publication":
		var request updateAgoraPublicationRequest
		if err := decodeStrict(payload, &request); err != nil ||
			(request.MaxBitrate == nil && request.Paused == nil && request.Published == nil) ||
			(request.MaxBitrate != nil && !validAgoraBitrate(*request.MaxBitrate)) {
			return nil, protocolViolation("native Agora update request is invalid")
		}
		if host == nil {
			return nil, missing
		}
		media, err := host.UpdateAgoraPublication(generation, connectionID, request.MaxBitrate, request.Paused, request.Published)
		result.responseEnvelope, result.Media = response(envelope, "agora-publication-updated"), media
		return result, err
	default: // close-agora-publication
		if err := decodeStrict(payload, &identity); err != nil {
			return nil, err
		}
		if host != nil {
			host.CloseAgoraPublication(generation, connectionID)
		}
		return response(envelope, "agora-publication-closed"), nil
	}
}

func validAgoraBitrate(bps uint32) bool {
	return bps >= 1000 && bps <= nativecapture.MaxVideoBitrate
}

func (session *Session) handlePublication(envelope requestEnvelope, payload []byte) (any, error) {
	var identity publicationIdentity
	if err := json.Unmarshal(payload, &identity); err != nil ||
		!validIdentities(identity.ShareID, identity.PublicationGeneration, identity.ConnectionID) {
		return nil, protocolViolation("native publication identity is invalid")
	}
	// Validate the command before looking up a possibly retired target.
	var servers []webrtc.ICEServer
	var answer publicationAnswerRequest
	var candidate publicationCandidateRequest
	var layers publicationLayersRequest
	var maxVideoBitratePerEdge *uint32
	switch envelope.Type {
	case "prepare-publication":
		var request preparePublicationRequest
		if err := decodeStrict(payload, &request); err != nil || !validUploadLimit(request.MaxVideoBitratePerEdge) {
			return nil, protocolViolation("native publication prepare request is invalid")
		}
		maxVideoBitratePerEdge = request.MaxVideoBitratePerEdge
		var err error
		servers, err = pionICEServers(request.ICEServers)
		if err != nil {
			return nil, err
		}
	case "close-publication", "publication-media":
		if err := decodeStrict(payload, &identity); err != nil {
			return nil, err
		}
	case "publication-answer":
		if err := decodeStrict(payload, &answer); err != nil {
			return nil, protocolViolation("native publication answer is invalid")
		}
		if !validSDP(answer.SDP) {
			return nil, errors.New("relayed publication answer is invalid")
		}
	case "publication-candidate":
		if err := decodeStrict(payload, &candidate); err != nil {
			return nil, protocolViolation("native publication candidate is invalid")
		}
		if !validCandidate(candidate.Candidate) {
			return nil, errors.New("relayed publication candidate is invalid")
		}
	case "publication-layers":
		if err := decodeStrict(payload, &layers); err != nil || layers.ActiveCount == nil || *layers.ActiveCount < 0 || *layers.ActiveCount > 3 {
			return nil, protocolViolation("native publication layer demand is invalid")
		}
	}
	host := session.current(identity.ShareID)
	if envelope.Type == "close-publication" {
		if host != nil {
			host.ClosePublication(identity.PublicationGeneration, identity.ConnectionID)
		}
		return response(envelope, "publication-closed"), nil
	}
	if host == nil {
		return nil, errors.New("native share does not exist")
	}
	result := publicationResponse{ShareID: identity.ShareID,
		PublicationGeneration: identity.PublicationGeneration, ConnectionID: identity.ConnectionID}
	if envelope.Type == "prepare-publication" {
		offer, media, err := host.PreparePublication(identity.PublicationGeneration, identity.ConnectionID, servers, maxVideoBitratePerEdge)
		if err != nil {
			return nil, err
		}
		result.responseEnvelope, result.SDP, result.Media = response(envelope, "publication-offer"), offer.SDP, media
		return result, nil
	}
	publication, err := host.Publication(identity.PublicationGeneration, identity.ConnectionID)
	if err != nil {
		return nil, err
	}
	accepted := ""
	switch envelope.Type {
	case "publication-media":
		result.responseEnvelope, result.Media = response(envelope, "publication-media"), publication.Media()
		return result, nil
	case "publication-answer":
		err = publication.SetAnswer(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer.SDP})
		accepted = "publication-answer-accepted"
	case "publication-candidate":
		err = publication.AddRemoteCandidate(candidate.Candidate)
		accepted = "publication-candidate-accepted"
	case "publication-layers":
		err = publication.SetActiveCount(*layers.ActiveCount)
		accepted = "publication-layers-accepted"
	}
	if err != nil {
		return nil, err
	}
	return response(envelope, accepted), nil
}
