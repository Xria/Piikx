package signal

import (
	"errors"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

// Debug screenshots are a Host-requested, in-memory exchange: Viewers upload
// one PNG each over HTTP, the Host downloads and then releases it. A newer
// round, Host departure, stopSharing and room close release a room's images.
//
// A clip round shares that round slot. Each Viewer records for clipSeconds
// and sends the file to the Host over its own direct data channel; the server
// keeps no file and relays only that connection's SDP and ICE candidates while
// the Viewer remains a target.
const (
	debugScreenshotCooldownMs = 5_000
	// A round with unanswered Viewers blocks a newer one for this long; the
	// Host stops waiting after 10 s, so a silent Viewer cannot hold the room.
	debugScreenshotBusyMs      = 15_000
	debugScreenshotTokenTTLMs  = 60_000
	debugScreenshotBudgetBytes = 64 << 20
	// A clip target may signal for its recording plus this transfer window.
	// The Host gives up 95 s after recording, so the window outlives its wait.
	debugClipTransferWindowMs = 105_000
)

var (
	ErrDebugScreenshotUnauthorized = errors.New("debug screenshot credential is not current")
	ErrDebugScreenshotStoreFull    = errors.New("debug screenshot store is full")
)

// DebugScreenshotUpload is the validated content of one Viewer upload.
type DebugScreenshotUpload struct {
	PNG        []byte
	Width      int
	Height     int
	Codec      string
	Route      string
	ColorSpace *protocol.DebugScreenshotColorSpace
}

type debugScreenshotTarget struct {
	peerID      string
	displayName protocol.DisplayName
	nonce       string
	expiresAtMs int64
}

type debugScreenshotImage struct {
	data        []byte
	expiresAtMs int64
}

type debugScreenshotRound struct {
	requestID     string
	hostSessionID string
	startedAtMs   int64
	// clipSeconds is zero for a screenshot round.
	clipSeconds int64
	// pending is keyed by Viewer session ID; images by download nonce.
	pending map[string]*debugScreenshotTarget
	images  map[string]debugScreenshotImage
}

// cooldownMs keeps a clip round from being replaced while it records.
func (round *debugScreenshotRound) cooldownMs() int64 {
	return debugScreenshotCooldownMs + round.clipSeconds*1_000
}

func (s *Server) requestDebugScreenshot(sess *session, actor *authenticatedSession, requestID string, clipSeconds int64) {
	if actor.role != protocol.RoleHost {
		s.sendError(sess, "FORBIDDEN", "Only the host may request debug screenshots")
		return
	}
	reject := func(reason string, retryAfterMs int64) {
		message := protocol.DebugScreenshotRejectedMessage{Type: "debug-screenshot-rejected", RequestID: requestID, Reason: reason}
		if retryAfterMs > 0 {
			retry := protocol.Int(retryAfterMs)
			message.RetryAfterMs = &retry
		}
		s.send(sess, message)
	}
	roomID := actor.roomID
	if !s.isCurrentSession(sess) || actor.shareGeneration == "" || s.activeHostShareGeneration(roomID) != actor.shareGeneration {
		reject("no-active-share", 0)
		return
	}
	now := s.now()
	if previous := s.debugScreenshots[roomID]; previous != nil {
		if wait := previous.startedAtMs + previous.cooldownMs() - now; wait > 0 {
			reject("cooldown", wait)
			return
		}
		// A clip Viewer reports no success to the server, so only screenshot
		// rounds hold the room after their cooldown.
		if previous.clipSeconds == 0 && len(previous.pending) > 0 && now < previous.startedAtMs+debugScreenshotBusyMs {
			reject("busy", 0)
			return
		}
		s.releaseDebugScreenshots(roomID)
	}
	round := &debugScreenshotRound{
		requestID: requestID, hostSessionID: sess.sessionID, startedAtMs: now, clipSeconds: clipSeconds,
		pending: map[string]*debugScreenshotTarget{}, images: map[string]debugScreenshotImage{},
	}
	targetTTLMs := int64(debugScreenshotTokenTTLMs)
	if clipSeconds > 0 {
		targetTTLMs = clipSeconds*1_000 + debugClipTransferWindowMs
	}
	targets := []protocol.DebugScreenshotTarget{}
	var requests []*session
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
		supported := viewerSession.debugScreenshot && (clipSeconds == 0 || viewerSession.debugClip)
		targets = append(targets, protocol.DebugScreenshotTarget{PeerID: viewer.PeerID, DisplayName: name, Supported: supported})
		if supported {
			round.pending[viewerSession.sessionID] = &debugScreenshotTarget{
				peerID: viewer.PeerID, displayName: name, nonce: opaqueID(), expiresAtMs: now + targetTTLMs,
			}
			requests = append(requests, viewerSession)
		}
	}
	s.debugScreenshots[roomID] = round
	s.send(sess, protocol.DebugScreenshotStartedMessage{Type: "debug-screenshot-started", RequestID: requestID, Targets: targets})
	for _, viewerSession := range requests {
		if clipSeconds > 0 {
			s.send(viewerSession, protocol.DebugClipRequestMessage{
				Type: "debug-clip-request", RequestID: requestID, Seconds: protocol.Int(clipSeconds),
			})
			continue
		}
		s.send(viewerSession, protocol.DebugScreenshotRequestMessage{
			Type: "debug-screenshot-request", RequestID: requestID,
			UploadToken: viewerSession.sessionID + "." + round.pending[viewerSession.sessionID].nonce,
		})
	}
}

// relayDebugClipSignal forwards one clip transfer signal between the round's
// Host and a current clip target. Late signals from a replaced round are dropped.
func (s *Server) relayDebugClipSignal(sess *session, actor *authenticatedSession, message protocol.DebugClipSignalMessage) {
	round := s.debugScreenshots[actor.roomID]
	if round == nil || round.clipSeconds == 0 || round.requestID != message.RequestID {
		return
	}
	now := s.now()
	forward := protocol.DebugClipSignalMessage{
		Type: "debug-clip-signal", RequestID: message.RequestID,
		Description: message.Description, Candidate: message.Candidate,
	}
	switch actor.role {
	case protocol.RoleHost:
		if round.hostSessionID != sess.sessionID || message.PeerID == "" {
			return
		}
		for viewerSessionID, target := range round.pending {
			if target.peerID == message.PeerID && now < target.expiresAtMs {
				s.sendToSession(viewerSessionID, forward)
				return
			}
		}
	case protocol.RoleViewer:
		target := round.pending[sess.sessionID]
		if message.PeerID != "" || target == nil || now >= target.expiresAtMs {
			return
		}
		forward.PeerID = target.peerID
		s.sendToSession(round.hostSessionID, forward)
	}
}

// failDebugScreenshot ends one Viewer's part of a round and tells the Host.
func (s *Server) failDebugScreenshot(roomID, viewerSessionID, requestID, reason string) {
	round := s.debugScreenshots[roomID]
	if round == nil || (requestID != "" && round.requestID != requestID) {
		return
	}
	target := round.pending[viewerSessionID]
	if target == nil {
		return
	}
	delete(round.pending, viewerSessionID)
	s.sendToSession(round.hostSessionID, protocol.DebugScreenshotFailedMessage{
		Type: "debug-screenshot-failed", RequestID: round.requestID,
		PeerID: target.peerID, DisplayName: target.displayName, Reason: reason,
	})
}

func (s *Server) disconnectDebugScreenshot(roomID string, role protocol.Role, sessionID string) {
	if role == protocol.RoleViewer {
		s.failDebugScreenshot(roomID, sessionID, "", "disconnected")
	} else if round := s.debugScreenshots[roomID]; round != nil && round.hostSessionID == sessionID {
		s.releaseDebugScreenshots(roomID)
	}
}

// releaseDebugScreenshots drops a room's round and returns its memory.
func (s *Server) releaseDebugScreenshots(roomID string) {
	round := s.debugScreenshots[roomID]
	if round == nil {
		return
	}
	for _, image := range round.images {
		s.debugScreenshotBytes -= int64(len(image.data))
	}
	delete(s.debugScreenshots, roomID)
}

func (s *Server) releaseDebugScreenshotImage(round *debugScreenshotRound, nonce string) {
	s.debugScreenshotBytes -= int64(len(round.images[nonce].data))
	delete(round.images, nonce)
}

// expireDebugScreenshots runs on the heartbeat; reads also check expiry.
func (s *Server) expireDebugScreenshots() {
	now := s.now()
	for roomID, round := range s.debugScreenshots {
		for nonce, image := range round.images {
			if now >= image.expiresAtMs {
				s.releaseDebugScreenshotImage(round, nonce)
			}
		}
		for sessionID, target := range round.pending {
			if now >= target.expiresAtMs {
				delete(round.pending, sessionID)
			}
		}
		if len(round.images) == 0 && len(round.pending) == 0 && now >= round.startedAtMs+round.cooldownMs() {
			delete(s.debugScreenshots, roomID)
		}
	}
}

// pendingDebugScreenshot resolves a Viewer upload credential. mu must be held.
func (s *Server) pendingDebugScreenshot(token string) (*debugScreenshotRound, string) {
	sessionID, nonce, valid := protocol.SessionTokenParts(token)
	if !valid {
		return nil, ""
	}
	sess := s.sessionsByID[sessionID]
	if s.closing || sess == nil || !sess.open() || sess.revoked || sess.authenticated == nil ||
		sess.authenticated.role != protocol.RoleViewer || !s.isCurrentSession(sess) {
		return nil, ""
	}
	round := s.debugScreenshots[sess.authenticated.roomID]
	if round == nil {
		return nil, ""
	}
	host := s.sessionsByID[round.hostSessionID]
	if host == nil || !host.open() || !s.isCurrentSession(host) {
		return nil, ""
	}
	target := round.pending[sessionID]
	if target == nil || s.now() >= target.expiresAtMs || target.nonce != nonce {
		return nil, ""
	}
	return round, sessionID
}

// AuthorizeDebugScreenshotUpload checks a Viewer credential before the body
// is read; StoreDebugScreenshot checks it again and consumes it.
func (s *Server) AuthorizeDebugScreenshotUpload(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	round, _ := s.pendingDebugScreenshot(token)
	return round != nil
}

func (s *Server) StoreDebugScreenshot(token string, upload DebugScreenshotUpload) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	size := int64(len(upload.PNG))
	if s.debugScreenshotBytes+size > debugScreenshotBudgetBytes {
		s.expireDebugScreenshots()
	}
	round, viewerSessionID := s.pendingDebugScreenshot(token)
	if round == nil {
		return ErrDebugScreenshotUnauthorized
	}
	if s.debugScreenshotBytes+size > debugScreenshotBudgetBytes {
		return ErrDebugScreenshotStoreFull
	}
	target := round.pending[viewerSessionID]
	delete(round.pending, viewerSessionID)
	nonce := opaqueID()
	// Keep only the uploaded bytes. The HTTP read buffer may have spare capacity.
	data := make([]byte, len(upload.PNG))
	copy(data, upload.PNG)
	round.images[nonce] = debugScreenshotImage{data: data, expiresAtMs: s.now() + debugScreenshotTokenTTLMs}
	s.debugScreenshotBytes += size
	s.sendToSession(round.hostSessionID, protocol.DebugScreenshotReadyMessage{
		Type: "debug-screenshot-ready", RequestID: round.requestID,
		PeerID: target.peerID, DisplayName: target.displayName,
		DownloadToken: round.hostSessionID + "." + nonce,
		Bytes:         protocol.Int(size), Width: protocol.Int(upload.Width), Height: protocol.Int(upload.Height),
		Codec: upload.Codec, Route: upload.Route, ColorSpace: upload.ColorSpace,
	})
	return nil
}

// storedDebugScreenshot resolves a Host download credential. mu must be held.
func (s *Server) storedDebugScreenshot(token string) (*debugScreenshotRound, string) {
	sessionID, nonce, valid := protocol.SessionTokenParts(token)
	if !valid {
		return nil, ""
	}
	sess := s.sessionsByID[sessionID]
	if s.closing || sess == nil || !sess.open() || sess.authenticated == nil ||
		sess.authenticated.role != protocol.RoleHost || !s.isCurrentSession(sess) {
		return nil, ""
	}
	round := s.debugScreenshots[sess.authenticated.roomID]
	if round == nil || round.hostSessionID != sessionID {
		return nil, ""
	}
	image, ok := round.images[nonce]
	if !ok {
		return nil, ""
	}
	if s.now() >= image.expiresAtMs {
		s.releaseDebugScreenshotImage(round, nonce)
		return nil, ""
	}
	return round, nonce
}

// DebugScreenshot returns a stored image without releasing it, so the Host may
// retry an interrupted download.
func (s *Server) DebugScreenshot(token string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	round, nonce := s.storedDebugScreenshot(token)
	if round == nil {
		return nil, false
	}
	return round.images[nonce].data, true
}

func (s *Server) ReleaseDebugScreenshot(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	round, nonce := s.storedDebugScreenshot(token)
	if round == nil {
		return false
	}
	s.releaseDebugScreenshotImage(round, nonce)
	return true
}
