package signal

import (
	"math"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

// relayUsageMessage reads this month's Agora metering for a room's share.
// Callers hold Server.mu; the relay keeps its own lock.
func (s *Server) relayUsageMessage(roomID string) (protocol.RelayUsageMessage, bool) {
	if s.router == nil || s.router.sfu == nil || s.router.sfu.agora == nil {
		return protocol.RelayUsageMessage{}, false
	}
	usage := s.router.sfu.agora.Usage(s.shares[roomID].generation)
	return protocol.RelayUsageMessage{
		Type:          "relay-usage",
		Month:         usage.Month,
		UsedSeconds:   protocol.Int(math.Ceil(usage.UsedSeconds)),
		BudgetSeconds: protocol.Int(math.Ceil(usage.BudgetSeconds)),
		ShareSeconds:  protocol.Int(math.Ceil(usage.ShareSeconds)),
		Exhausted:     usage.Exhausted,
		Unavailable:   usage.Unavailable,
	}, true
}

// sendRelayUsage reports metering to one session. Only authenticated Hosts
// receive it; a forced send ignores the change check. Callers hold Server.mu.
func (s *Server) sendRelayUsage(sess *session, roomID string, force bool) {
	if sess == nil || sess.authenticated == nil || sess.authenticated.role != protocol.RoleHost {
		return
	}
	message, ok := s.relayUsageMessage(roomID)
	if !ok {
		return
	}
	if !force && sess.relayUsageSent && sess.relayUsage == message {
		return
	}
	sess.relayUsage = message
	sess.relayUsageSent = true
	s.send(sess, message)
}

// pushRelayUsage updates connected Hosts from the heartbeat. It sends only
// when the numbers changed, so an idle room stays quiet.
func (s *Server) pushRelayUsage() {
	if s.router == nil || s.router.sfu == nil || s.router.sfu.agora == nil {
		return
	}
	for sess := range s.sessions.All() {
		if sess.authenticated == nil {
			continue
		}
		s.sendRelayUsage(sess, sess.authenticated.roomID, false)
	}
}
