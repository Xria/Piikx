package signal

import (
	"crypto/subtle"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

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

// ViewerReportRoom checks authority before reading the body and consumes it
// after the read. Either check can fail after the Viewer leaves or is replaced.
func (s *Server) ViewerReportRoom(token string, consume bool) string {
	sessionID, nonce, valid := protocol.ViewerReportTokenParts(token)
	if !valid {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessionsByID[sessionID]
	if s.closing || sess == nil || !sess.open() || sess.revoked ||
		sess.authenticated == nil || sess.authenticated.role != protocol.RoleViewer ||
		s.now() >= sess.viewerReportExpiresAtMs ||
		subtle.ConstantTimeCompare([]byte(nonce), []byte(sess.viewerReportNonce)) != 1 || !s.isCurrentSession(sess) {
		return ""
	}
	if consume {
		sess.viewerReportNonce = ""
	}
	return sess.authenticated.roomID
}
