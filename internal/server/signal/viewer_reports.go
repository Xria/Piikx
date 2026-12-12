package signal

import (
	"crypto/subtle"

	"github.com/TNTcraftHIM/Piik/internal/server/monitor"
	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

const (
	viewerReportCooldownMs  = 30_000
	reportTokenTTLMs        = 60_000
	reportAutoIntervalMs    = 4 * 60_000
	reportManualCooldownMs  = 60_000
	reportFailureCooldownMs = 60_000
)

type viewerReportRound struct {
	requestID     string
	hostSessionID string
	startedAtMs   int64
	pending       map[string]*viewerReportTarget // keyed by Viewer session ID
}

type viewerReportTarget struct {
	peerID      string
	displayName protocol.DisplayName
	nonce       string
	expiresAtMs int64
}

// DebugReportGrant identifies the archive classification and, for a
// host-requested Viewer upload, the round that receives the saved result.
type DebugReportGrant struct {
	RoomID        string
	Role          string
	Manual        bool
	Receipt       bool
	RequestID     string
	HostSessionID string
	PeerID        string
	DisplayName   protocol.DisplayName
	ReportFor     monitor.FailureRef
}

// issueLegacyViewerReportToken answers the pre-classification Viewer message.
// It keeps the old message shape while sharing the classified automatic token
// state, so old Viewers keep uploading to the Viewer auto archive.
func (s *Server) issueLegacyViewerReportToken(sess *session, authenticated *authenticatedSession) {
	if authenticated.role != protocol.RoleViewer {
		return
	}
	token, ok := s.issueAutomaticReportToken(sess, authenticated)
	if !ok {
		return
	}
	s.send(sess, protocol.ViewerReportUploadMessage{
		Type: "viewer-report-upload", UploadToken: token,
	})
}

// issueDebugReportToken issues an automatic or self-initiated manual token for
// the authenticated role. Tokens are single-use and bounded by the store.
func (s *Server) issueDebugReportToken(sess *session, authenticated *authenticatedSession, manual bool) {
	now := s.now()
	if !s.reportUpload || now < 0 {
		return
	}
	var token string
	var ok bool
	if manual {
		if now < sess.nextReportManualAtMs {
			return
		}
		sess.reportManualNonce = opaqueID()
		sess.reportManualExpiresAtMs = now + reportTokenTTLMs
		sess.nextReportManualAtMs = now + reportManualCooldownMs
		token, ok = sess.sessionID+"."+sess.reportManualNonce, true
	} else {
		token, ok = s.issueAutomaticReportToken(sess, authenticated)
	}
	if !ok {
		return
	}
	s.send(sess, protocol.DebugReportUploadMessage{
		Type: "debug-report-upload", UploadToken: token,
		Role: string(authenticated.role), Manual: manual,
	})
}

// issueAutomaticReportToken shares the periodic token state across both roles
// and the legacy Viewer message. The caller holds the signaling lock.
func (s *Server) issueAutomaticReportToken(sess *session, authenticated *authenticatedSession) (string, bool) {
	now := s.now()
	if !s.reportUpload || now < sess.nextReportAutoAtMs || authenticated == nil {
		return "", false
	}
	role := authenticated.role
	if role != protocol.RoleHost && role != protocol.RoleViewer {
		return "", false
	}
	sess.reportAutoNonce = opaqueID()
	sess.reportAutoExpiresAtMs = now + reportTokenTTLMs
	sess.nextReportAutoAtMs = now + reportAutoIntervalMs
	return sess.sessionID + "." + sess.reportAutoNonce, true
}

func (s *Server) requestViewerReports(sess *session, actor *authenticatedSession, requestID string) {
	if actor.role != protocol.RoleHost {
		s.sendError(sess, "FORBIDDEN", "Only the host may request viewer reports")
		return
	}
	if !s.isCurrentSession(sess) {
		return
	}
	if !s.reportUpload {
		s.send(sess, protocol.ViewerReportRejectedMessage{
			Type: "viewer-report-rejected", RequestID: requestID, Reason: "unavailable",
		})
		return
	}
	roomID, now := actor.roomID, s.now()
	if previous := s.viewerReportRounds[roomID]; previous != nil {
		if wait := previous.startedAtMs + viewerReportCooldownMs - now; wait > 0 {
			retry := protocol.Int(wait)
			s.send(sess, protocol.ViewerReportRejectedMessage{
				Type: "viewer-report-rejected", RequestID: requestID, Reason: "cooldown", RetryAfterMs: &retry,
			})
			return
		}
	}
	round := &viewerReportRound{
		requestID: requestID, hostSessionID: sess.sessionID, startedAtMs: now,
		pending: make(map[string]*viewerReportTarget),
	}
	var targets []protocol.ViewerReportTarget
	var ready []*session
	for _, viewer := range s.store.GetConnectedViewers(roomID) {
		viewerSession := s.sessionsByID[viewer.SessionID]
		if viewerSession == nil || !viewerSession.open() || viewerSession.authenticated == nil ||
			viewerSession.authenticated.role != protocol.RoleViewer || viewerSession.authenticated.roomID != roomID {
			continue
		}
		name := protocol.DisplayName(protocol.DefaultViewerDisplayName)
		if viewerSession.authenticated.displayName != nil {
			name = protocol.DisplayName(*viewerSession.authenticated.displayName)
		}
		status := "unsupported"
		switch viewerSession.viewerReportStatus {
		case "ready":
			status = "waiting"
			round.pending[viewerSession.sessionID] = &viewerReportTarget{
				peerID: viewer.PeerID, displayName: name, nonce: opaqueID(), expiresAtMs: now + reportTokenTTLMs,
			}
			ready = append(ready, viewerSession)
		case "debug-disabled":
			status = "debug-disabled"
		}
		targets = append(targets, protocol.ViewerReportTarget{PeerID: viewer.PeerID, DisplayName: name, Status: status})
	}
	s.viewerReportRounds[roomID] = round
	s.send(sess, protocol.ViewerReportStartedMessage{Type: "viewer-report-started", RequestID: requestID, Targets: targets})
	for _, viewer := range ready {
		s.send(viewer, protocol.ViewerReportRequestMessage{
			Type: "viewer-report-request", RequestID: requestID,
			UploadToken: viewer.sessionID + "." + round.pending[viewer.sessionID].nonce,
		})
	}
}

// collectFailedViewerReport requests a diagnostic for a monitored watch failure.
// The caller holds the signaling lock.
func (s *Server) collectFailedViewerReport(roomID, peerID string, ref monitor.FailureRef) {
	now := s.now()
	if !s.reportUpload || now < 0 {
		return
	}
	viewer, ok := s.store.GetConnectedViewer(roomID, peerID)
	if !ok {
		return
	}
	sess := s.sessionsByID[viewer.SessionID]
	if sess == nil || !sess.open() || sess.authenticated == nil ||
		sess.authenticated.role != protocol.RoleViewer || sess.authenticated.roomID != roomID ||
		!s.isCurrentSession(sess) || sess.viewerReportStatus != "ready" || now < sess.nextReportFailureAtMs {
		return
	}
	// The Viewer only keeps one pending legacy upload. Preserve the Host's request.
	if round := s.viewerReportRounds[roomID]; round != nil && round.pending[sess.sessionID] != nil {
		return
	}
	sess.reportFailureNonce = opaqueID()
	sess.reportFailureRef = ref
	sess.reportFailureExpiresAtMs = now + reportTokenTTLMs
	sess.nextReportFailureAtMs = now + reportFailureCooldownMs
	s.send(sess, protocol.ViewerReportRequestMessage{
		Type: "viewer-report-request", RequestID: opaqueID(),
		UploadToken: sess.sessionID + "." + sess.reportFailureNonce,
	})
}

func (s *Server) failViewerReport(roomID, viewerSessionID, requestID, reason string) {
	round := s.viewerReportRounds[roomID]
	if round == nil || (requestID != "" && round.requestID != requestID) {
		return
	}
	target := round.pending[viewerSessionID]
	if target == nil {
		return
	}
	delete(round.pending, viewerSessionID)
	if host := s.viewerReportHost(round); host != nil {
		s.send(host, protocol.ViewerReportFailedMessage{
			Type: "viewer-report-failed", RequestID: round.requestID,
			PeerID: target.peerID, DisplayName: target.displayName, Reason: reason,
		})
	}
}

func (s *Server) disconnectViewerReport(roomID string, role protocol.Role, sessionID string) {
	if role == protocol.RoleViewer {
		s.failViewerReport(roomID, sessionID, "", "disconnected")
	} else if round := s.viewerReportRounds[roomID]; round != nil && round.hostSessionID == sessionID {
		clear(round.pending)
		round.hostSessionID = ""
	}
}

func (s *Server) expireViewerReportRounds() {
	now := s.now()
	for roomID, round := range s.viewerReportRounds {
		for sessionID, target := range round.pending {
			if now >= target.expiresAtMs {
				s.failViewerReport(roomID, sessionID, round.requestID, "timeout")
			}
		}
		if len(round.pending) == 0 && now >= round.startedAtMs+viewerReportCooldownMs {
			delete(s.viewerReportRounds, roomID)
		}
	}
}

func (s *Server) viewerReportHost(round *viewerReportRound) *session {
	host := s.sessionsByID[round.hostSessionID]
	if host != nil && host.open() && s.isCurrentSession(host) {
		return host
	}
	return nil
}

// AuthorizeDebugReportUpload checks authority before reading the body and
// returns the session role the token belongs to.
func (s *Server) AuthorizeDebugReportUpload(token string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	grant, ok := s.debugReportGrant(token, false)
	return grant.Role, ok
}

// ConsumeDebugReportToken rechecks authority and retires the one-use token.
func (s *Server) ConsumeDebugReportToken(token string) (DebugReportGrant, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.debugReportGrant(token, true)
}

// debugReportGrant requires the signaling lock for every token path.
func (s *Server) debugReportGrant(token string, consume bool) (DebugReportGrant, bool) {
	sessionID, nonce, valid := protocol.SessionTokenParts(token)
	if !valid {
		return DebugReportGrant{}, false
	}
	sess := s.sessionsByID[sessionID]
	if s.closing || sess == nil || !sess.open() || sess.revoked ||
		sess.authenticated == nil || !s.isCurrentSession(sess) {
		return DebugReportGrant{}, false
	}
	role, roomID, now := sess.authenticated.role, sess.authenticated.roomID, s.now()
	if role != protocol.RoleHost && role != protocol.RoleViewer {
		return DebugReportGrant{}, false
	}
	if now < sess.reportAutoExpiresAtMs &&
		subtle.ConstantTimeCompare([]byte(nonce), []byte(sess.reportAutoNonce)) == 1 {
		if consume {
			sess.reportAutoNonce = ""
		}
		return DebugReportGrant{RoomID: roomID, Role: string(role)}, true
	}
	if now < sess.reportManualExpiresAtMs &&
		subtle.ConstantTimeCompare([]byte(nonce), []byte(sess.reportManualNonce)) == 1 {
		if consume {
			sess.reportManualNonce = ""
		}
		return DebugReportGrant{RoomID: roomID, Role: string(role), Manual: true, Receipt: true}, true
	}
	if role != protocol.RoleViewer {
		return DebugReportGrant{}, false
	}
	if now < sess.reportFailureExpiresAtMs &&
		subtle.ConstantTimeCompare([]byte(nonce), []byte(sess.reportFailureNonce)) == 1 {
		ref := sess.reportFailureRef
		if consume {
			sess.reportFailureNonce = ""
			sess.reportFailureRef = monitor.FailureRef{}
		}
		return DebugReportGrant{RoomID: roomID, Role: string(role), ReportFor: ref}, true
	}
	// Legacy host-requested Viewer upload: the round owns the token and the
	// host receives the saved/failed message after the write.
	round := s.viewerReportRounds[roomID]
	if round == nil || s.viewerReportHost(round) == nil {
		return DebugReportGrant{}, false
	}
	target := round.pending[sessionID]
	if target == nil || now >= target.expiresAtMs ||
		subtle.ConstantTimeCompare([]byte(nonce), []byte(target.nonce)) != 1 {
		return DebugReportGrant{}, false
	}
	if consume {
		delete(round.pending, sessionID)
	}
	return DebugReportGrant{
		RoomID: roomID, Role: string(protocol.RoleViewer), Manual: true,
		RequestID: round.requestID, HostSessionID: round.hostSessionID,
		PeerID: target.peerID, DisplayName: target.displayName,
	}, true
}

func (s *Server) CompleteManualDebugReport(grant DebugReportGrant, filename, savedAt string) {
	s.sendManualDebugReportResult(grant, protocol.ViewerReportSavedMessage{
		Type: "viewer-report-saved", RequestID: grant.RequestID, PeerID: grant.PeerID,
		DisplayName: grant.DisplayName, Filename: filename, SavedAt: savedAt,
	})
}

func (s *Server) FailManualDebugReport(grant DebugReportGrant, reason string) {
	s.sendManualDebugReportResult(grant, protocol.ViewerReportFailedMessage{
		Type: "viewer-report-failed", RequestID: grant.RequestID, PeerID: grant.PeerID,
		DisplayName: grant.DisplayName, Reason: reason,
	})
}

func (s *Server) sendManualDebugReportResult(grant DebugReportGrant, result protocol.ServerMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	round := s.viewerReportRounds[grant.RoomID]
	if s.closing || round == nil || round.requestID != grant.RequestID || round.hostSessionID != grant.HostSessionID {
		return
	}
	if host := s.viewerReportHost(round); host != nil {
		s.send(host, result)
	}
}
