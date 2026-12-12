package signal

// Viewer presence, Host status, disconnect handling and room termination run
// with Server.mu held, so each effect observes the current room membership.

import (
	"fmt"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
	"github.com/TNTcraftHIM/Piik/internal/server/room"
)

// viewerKey scopes grace timers and quality evidence to one room participant.
func viewerKey(roomID, peerID string) string { return roomID + ":" + peerID }

// The message dispatcher has already checked current room membership.
func (s *Server) setViewerReceiveFailure(actor *authenticatedSession, message protocol.ViewerReceiveFailureMessage) {
	share := s.shares[actor.roomID]
	if actor.role != protocol.RoleViewer || message.ShareGeneration == "" ||
		message.ShareGeneration != share.generation || share.receiveFailures[actor.peerID] == message.Failure {
		return
	}
	if share.receiveFailures == nil {
		share.receiveFailures = make(map[string]protocol.VideoReceiveFailure)
		s.shares[actor.roomID] = share
	}
	share.receiveFailures[actor.peerID] = message.Failure
	s.monitorFirstWatchFailure(actor.roomID, actor.peerID, string(message.Failure))
	s.sendViewerPresence(actor.roomID)
}

// sendViewerPresence lists the host entry first
// when it has a display name, then viewers in store order; recipients are
// the opted-in host first, then opted-in viewers in store order, deduped by
// connection.
func (s *Server) sendViewerPresence(roomID string) {
	if _, deferred := s.deferredViewerPresenceRooms[roomID]; deferred {
		return
	}

	connectedViewers := s.store.GetConnectedViewers(roomID)
	receiveFailures := s.shares[roomID].receiveFailures
	viewers := []protocol.ParticipantPresenceEntry{}
	host, hasHost := s.store.GetConnectedHost(roomID)
	var hostSession *session
	var hostState *authenticatedSession
	if hasHost {
		hostSession = s.sessionsByID[host.SessionID]
		if hostSession != nil {
			hostState = hostSession.authenticated
		}
	}
	if hasHost && hostSession != nil && hostState != nil &&
		hostState.role == protocol.RoleHost &&
		hostState.roomID == roomID &&
		hostState.peerID == host.PeerID &&
		hostState.displayName != nil {
		viewers = append(viewers, protocol.HostPresenceEntry(
			host.PeerID, protocol.DisplayName(*hostState.displayName), hostState.accent))
	}

	for _, viewer := range connectedViewers {
		viewerState := s.authenticatedOf(viewer.SessionID)
		if viewerState == nil ||
			viewerState.role != protocol.RoleViewer ||
			viewerState.roomID != roomID ||
			viewerState.peerID != viewer.PeerID ||
			viewerState.displayName == nil {
			continue
		}
		upstream := s.router.getViewerRouteUpstream(roomID, viewer.PeerID)
		activeEdge, hasActiveEdge := s.router.resolveActiveViewerMediaEdge(roomID, viewer.PeerID)
		rm, _ := s.router.rooms.Get(roomID)
		mediaReady := hasActiveEdge && upstream.Kind != "none" &&
			rm != nil && rm.controller != nil && rm.controller.SourceVideoReady(viewer.PeerID)
		if mediaReady {
			if activeEdge.upstream.Kind == "sfu" {
				mediaReady = upstream.Kind == "sfu"
			} else {
				mediaReady = upstream.Kind == "peer" && activeEdge.upstream.PeerID == upstream.PeerID
			}
		}
		entry := protocol.NewViewerPresenceEntry(
			viewer.PeerID, protocol.DisplayName(*viewerState.displayName), upstream, mediaReady, viewerState.accent)
		if mediaReady {
			delete(receiveFailures, viewer.PeerID)
		}
		entry.ReceiveFailure = receiveFailures[viewer.PeerID]
		viewers = append(viewers, entry)
	}
	message := protocol.ViewerPresenceMessage{
		Type:    "viewer-presence",
		Viewers: viewers,
	}
	seen := map[*session]struct{}{}
	if hostSession != nil && hostState != nil && hostState.viewerPresence {
		s.send(hostSession, message)
		seen[hostSession] = struct{}{}
	}
	// The Host's copy is already encoded. Strip private evidence before encoding the Viewer copy.
	for i := range viewers {
		viewers[i].ReceiveFailure = ""
	}
	encoded, err := protocol.EncodeServerMessage(message)
	if err != nil {
		panic(err)
	}

	for _, viewer := range connectedViewers {
		viewerSession := s.sessionsByID[viewer.SessionID]
		if _, duplicate := seen[viewerSession]; viewerSession == nil || duplicate {
			continue
		}
		viewerState := viewerSession.authenticated
		if viewerState != nil &&
			viewerState.role == protocol.RoleViewer &&
			viewerState.roomID == roomID &&
			viewerState.peerID == viewer.PeerID &&
			viewerState.viewerPresence {
			s.sendEncoded(viewerSession, encoded)
			seen[viewerSession] = struct{}{}
		}
	}
}

func (s *Server) broadcastHostStatus(roomID string, online, paused bool) {
	for _, viewer := range s.store.GetConnectedViewers(roomID) {
		s.sendToSession(viewer.SessionID, protocol.HostStatusMessage{
			Type:   "host-status",
			Online: online,
			Paused: paused,
		})
	}
}

// handleDisconnect runs once, from the reader
// goroutine's exit.
func (s *Server) handleDisconnect(sess *session) {
	if !s.sessions.Has(sess) {
		return
	}
	sess.clearAuthenticationTimer()
	delete(s.senderQualityRateBySession, sess.sessionID)
	s.sessions.Delete(sess)
	if s.sessionsByID[sess.sessionID] == sess {
		delete(s.sessionsByID, sess.sessionID)
	}
	if actor := sess.authenticated; actor != nil && !s.closing {
		s.disconnectDebugScreenshot(actor.roomID, actor.role, sess.sessionID)
		s.disconnectViewerReport(actor.roomID, actor.role, sess.sessionID)
	}
	if sess.revoked {
		return
	}
	if sess.authenticated == nil {
		s.unauthenticatedConnections--
		return
	}
	if s.closing {
		return
	}

	disconnected, err := s.store.DisconnectParticipant(
		sess.authenticated.roomID, sess.authenticated.peerID, sess.sessionID)
	if err != nil {
		panic(fmt.Errorf("room store failed during disconnect: %w", err))
	}
	if disconnected == nil {
		return
	}
	if disconnected.Role == protocol.RoleHost {
		s.monitorHostDisconnected(disconnected.RoomID)
	}
	s.router.disconnectParticipant(disconnected.RoomID, disconnected.PeerID, sess.sessionID)
	s.disconnectRoomVoice(disconnected.RoomID, disconnected.PeerID, sess.sessionID)
	s.refreshRemoteInputMembers(disconnected.RoomID)
	if disconnected.Role == protocol.RoleHost {
		s.broadcastHostStatus(disconnected.RoomID, false, false)
		s.sendViewerPresence(disconnected.RoomID)
		return
	}

	s.sendViewerPresence(disconnected.RoomID)

	// The registered pointer rejects stale grace callbacks; the store then
	// guards against removing a Viewer that has already reconnected.
	roomID, peerID := disconnected.RoomID, disconnected.PeerID
	key := viewerKey(roomID, peerID)
	timer := &graceTimer{}
	if s.shares[roomID].monitorShare != nil {
		timer.disconnectedAtMs = s.now()
	}
	timer.stop = s.afterFunc(time.Duration(s.viewerDisconnectGraceMs)*time.Millisecond, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.viewerGraceTimers[key] != timer {
			return
		}
		if s.store.RemoveDisconnectedViewer(roomID, peerID) {
			if voice := s.voices[roomID]; voice != nil {
				delete(voice.members, peerID)
				s.syncRoomVoice(roomID)
			}
			s.clearViewerState(roomID, peerID)
			s.router.removeViewer(roomID, peerID)
		}
		delete(s.viewerGraceTimers, key)
	})
	s.viewerGraceTimers[key] = timer
}

// stopSharing sends sharing-stopped then host-status to each viewer.
// The share generation deliberately survives.
func (s *Server) stopSharing(roomID string) {
	s.monitorShareStopped(roomID)
	var restoreRoomPolicy bool
	if current, ok := s.shares[roomID]; ok {
		restoreRoomPolicy = current.routePolicy != nil && current.routePolicy.SfuOnly && !s.router.sfuOnly
		if host, connected := s.store.GetConnectedHost(roomID); connected {
			if sess := s.sessionsByID[host.SessionID]; sess != nil && sess.authenticated != nil &&
				sess.authenticated.shareGeneration == current.generation {
				sess.authenticated.shareGeneration = ""
			}
		}
		s.shares[roomID] = roomShare{generation: current.generation, monitorSeq: current.monitorSeq}
	}
	s.broadcastAudioPresence(roomID)
	s.broadcastCoPlayPresence(roomID)
	s.releaseDebugScreenshots(roomID)
	s.clearRoomViewerEvidence(roomID)
	s.router.stopRoom(roomID)
	if restoreRoomPolicy {
		s.router.setRoutePolicy(roomID, s.routePolicyOf(roomID))
	}
	for _, viewer := range s.store.GetConnectedViewers(roomID) {
		s.sendToSession(viewer.SessionID, protocol.SharingStoppedMessage{Type: "sharing-stopped"})
		s.sendToSession(viewer.SessionID, protocol.HostStatusMessage{
			Type:   "host-status",
			Online: false,
			Paused: false,
		})
	}
	// The stopped share's final metering lets the Host show what it cost.
	if host, connected := s.store.GetConnectedHost(roomID); connected {
		s.sendRelayUsage(s.sessionsByID[host.SessionID], roomID, true)
	}
}

// abandonRoom leaves store-error mapping to its caller.
func (s *Server) abandonRoom(roomID string) error {
	abandoned, err := s.store.AbandonRoom(roomID)
	if err != nil {
		return err
	}
	if abandoned == nil {
		return nil
	}
	s.closeRoom(*abandoned)
	return nil
}

// closeRoom closes the host session first, then
// viewers in store order, each told room-closed then closed with 1000.
func (s *Server) closeRoom(closed room.ClosedRoom) {
	s.monitorShareStopped(closed.RoomID)
	s.closeRoomVoice(closed.RoomID)
	s.clearRoomGraceTimers(closed.RoomID)
	s.clearRoomViewerEvidence(closed.RoomID)
	s.router.deleteRoom(closed.RoomID)
	delete(s.shares, closed.RoomID)
	s.releaseDebugScreenshots(closed.RoomID)
	delete(s.viewerReportRounds, closed.RoomID)
	for _, sessionID := range closed.SessionIDs {
		sess := s.sessionsByID[sessionID]
		if sess == nil {
			continue
		}
		s.send(sess, protocol.RoomClosedMessage{Type: "room-closed", Reason: "host-ended"})
		sess.close(websocket.StatusNormalClosure, "Room abandoned")
	}
}

// revokeGrantViewers makes three separate passes
// over the revoked viewers, with presence deferred until the end.
func (s *Server) revokeGrantViewers(roomID string, update room.ViewerGrantUpdate) {
	if len(update.RevokedViewers) == 0 {
		return
	}
	// The store has already removed their admission. Retire input identity as
	// well; a shared relay's media connection may survive this Viewer leaving.
	s.refreshRemoteInputMembers(roomID)
	s.deferredViewerPresenceRooms[roomID] = struct{}{}
	func() {
		defer delete(s.deferredViewerPresenceRooms, roomID)
		for _, viewer := range update.RevokedViewers {
			s.clearViewerState(roomID, viewer.PeerID)
			if viewer.SessionID == "" {
				continue
			}
			s.failDebugScreenshot(roomID, viewer.SessionID, "", "disconnected")
			s.failViewerReport(roomID, viewer.SessionID, "", "disconnected")
			s.sendToSession(viewer.SessionID, protocol.ViewerGrantRevokedMessage{
				Type:                          "viewer-grant-revoked",
				ViewerAuthorizationGeneration: update.PreviousViewerAuthorizationGeneration,
			})
		}

		for _, viewer := range update.RevokedViewers {
			s.router.removeViewer(roomID, viewer.PeerID)
		}

		for _, viewer := range update.RevokedViewers {
			if viewer.SessionID != "" {
				s.closeRevokedViewerSession(viewer.SessionID)
			}
			if voice := s.voices[roomID]; voice != nil {
				delete(voice.members, viewer.PeerID)
			}
		}
		s.syncVoiceDemand(roomID)
		s.syncRoomVoice(roomID)
	}()
	s.sendViewerPresence(roomID)
}

// closeRevokedViewerSession deauthorizes
// before the close so queued callbacks of the old generation cannot route
// signaling after the persistent authorization commit.
func (s *Server) closeRevokedViewerSession(sessionID string) {
	sess := s.sessionsByID[sessionID]
	if sess == nil {
		return
	}
	if sess.sessionID == sessionID {
		sess.clearAuthenticationTimer()
		sess.revoked = true
	}
	if s.sessionsByID[sessionID] == sess {
		delete(s.sessionsByID, sessionID)
	}
	sess.close(websocket.StatusCode(protocol.SignalCloseViewerAccessRevoked), "Viewer access revoked")
}

func (s *Server) clearViewerGrace(roomID, peerID string) {
	key := viewerKey(roomID, peerID)
	if timer, ok := s.viewerGraceTimers[key]; ok {
		timer.stop()
		delete(s.viewerGraceTimers, key)
	}
}

func (s *Server) clearViewerState(roomID, peerID string) {
	if s.shares[roomID].monitorShare != nil {
		leftAt := s.now()
		if timer := s.viewerGraceTimers[viewerKey(roomID, peerID)]; timer != nil {
			leftAt = timer.disconnectedAtMs
		}
		s.monitorViewerLeft(roomID, peerID, leftAt)
	}
	s.clearViewerGrace(roomID, peerID)
	s.clearViewerEvidence(roomID, peerID)
	delete(s.shares[roomID].receiveFailures, peerID)
}

// clearRoomGraceTimers scans by room prefix; Go maps allow deletion during range.
func (s *Server) clearRoomGraceTimers(roomID string) {
	prefix := roomID + ":"
	for key, timer := range s.viewerGraceTimers {
		if strings.HasPrefix(key, prefix) {
			timer.stop()
			delete(s.viewerGraceTimers, key)
		}
	}
}

func (s *Server) clearRoomViewerEvidence(roomID string) {
	prefix := roomID + ":"
	for key := range s.viewerQualityEvidenceGates {
		if strings.HasPrefix(key, prefix) {
			delete(s.viewerQualityEvidenceGates, key)
		}
	}
	for key := range s.viewerQualityEvidenceAttempts {
		if strings.HasPrefix(key, prefix) {
			delete(s.viewerQualityEvidenceAttempts, key)
		}
	}
}

// clearViewerEvidence drops one viewer's evidence gate and rate stamp.
func (s *Server) clearViewerEvidence(roomID, viewerPeerID string) {
	key := viewerKey(roomID, viewerPeerID)
	delete(s.viewerQualityEvidenceGates, key)
	delete(s.viewerQualityEvidenceAttempts, key)
}
