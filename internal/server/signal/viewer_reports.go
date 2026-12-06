package signal

import (
	"crypto/subtle"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

const (
	viewerReportCooldownMs = 30_000
	viewerReportTokenTTLMs = 60_000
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

// ViewerReportGrant identifies the archive destination and, for a manual
// upload, the round that should receive the result once the write completes.
type ViewerReportGrant struct {
	RoomID        string
	Manual        bool
	RequestID     string
	HostSessionID string
	PeerID        string
	DisplayName   protocol.DisplayName
}

// issueViewerReportToken runs under the signaling lock for a current session.
func (s *Server) issueViewerReportToken(sess *session, authenticated *authenticatedSession) {
	now := s.now()
	if !s.viewerReportUpload || authenticated.role != protocol.RoleViewer || now < sess.nextViewerReportAtMs {
		return
	}
	sess.viewerReportNonce = opaqueID()
	sess.viewerReportExpiresAtMs = now + time.Minute.Milliseconds()
	sess.nextViewerReportAtMs = now + (4 * time.Minute).Milliseconds()
	s.send(sess, protocol.ViewerReportUploadMessage{
		Type:        "viewer-report-upload",
		UploadToken: sess.sessionID + "." + sess.viewerReportNonce,
	})
}

func (s *Server) requestViewerReports(sess *session, actor *authenticatedSession, requestID string) {
	if actor.role != protocol.RoleHost {
		s.sendError(sess, "FORBIDDEN", "Only the host may request viewer reports")
		return
	}
	if !s.isCurrentSession(sess) {
		return
	}
	if !s.viewerReportUpload {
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
				peerID: viewer.PeerID, displayName: name, nonce: opaqueID(), expiresAtMs: now + viewerReportTokenTTLMs,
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

// AuthorizeViewerReportUpload checks authority before reading the body.
func (s *Server) AuthorizeViewerReportUpload(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.viewerReportGrant(token, false)
	return ok
}

// ConsumeViewerReportToken rechecks authority and retires the one-use token.
func (s *Server) ConsumeViewerReportToken(token string) (ViewerReportGrant, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewerReportGrant(token, true)
}

// viewerReportGrant requires the signaling lock for both token paths.
func (s *Server) viewerReportGrant(token string, consume bool) (ViewerReportGrant, bool) {
	sessionID, nonce, valid := protocol.SessionTokenParts(token)
	if !valid {
		return ViewerReportGrant{}, false
	}
	sess := s.sessionsByID[sessionID]
	if s.closing || sess == nil || !sess.open() || sess.revoked ||
		sess.authenticated == nil || sess.authenticated.role != protocol.RoleViewer || !s.isCurrentSession(sess) {
		return ViewerReportGrant{}, false
	}
	roomID, now := sess.authenticated.roomID, s.now()
	if now < sess.viewerReportExpiresAtMs && subtle.ConstantTimeCompare([]byte(nonce), []byte(sess.viewerReportNonce)) == 1 {
		if consume {
			sess.viewerReportNonce = ""
		}
		return ViewerReportGrant{RoomID: roomID}, true
	}
	round := s.viewerReportRounds[roomID]
	if round == nil || s.viewerReportHost(round) == nil {
		return ViewerReportGrant{}, false
	}
	target := round.pending[sessionID]
	if target == nil || now >= target.expiresAtMs || subtle.ConstantTimeCompare([]byte(nonce), []byte(target.nonce)) != 1 {
		return ViewerReportGrant{}, false
	}
	if consume {
		delete(round.pending, sessionID)
	}
	return ViewerReportGrant{
		RoomID: roomID, Manual: true, RequestID: round.requestID, HostSessionID: round.hostSessionID,
		PeerID: target.peerID, DisplayName: target.displayName,
	}, true
}

func (s *Server) CompleteManualViewerReport(grant ViewerReportGrant, filename, savedAt string) {
	s.sendManualViewerReportResult(grant, protocol.ViewerReportSavedMessage{
		Type: "viewer-report-saved", RequestID: grant.RequestID, PeerID: grant.PeerID,
		DisplayName: grant.DisplayName, Filename: filename, SavedAt: savedAt,
	})
}

func (s *Server) FailManualViewerReport(grant ViewerReportGrant, reason string) {
	s.sendManualViewerReportResult(grant, protocol.ViewerReportFailedMessage{
		Type: "viewer-report-failed", RequestID: grant.RequestID, PeerID: grant.PeerID,
		DisplayName: grant.DisplayName, Reason: reason,
	})
}

func (s *Server) sendManualViewerReportResult(grant ViewerReportGrant, result protocol.ServerMessage) {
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
