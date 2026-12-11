package signal

import "github.com/TNTcraftHIM/Piik/internal/server/protocol"

type OnlineSnapshot struct {
	Shares  int `json:"shares"`
	Viewers int `json:"viewers"`
}

// OnlineSnapshot counts current authenticated connections. A paused share is
// still open, and an authenticated viewer can be waiting for a host to start.
func (s *Server) OnlineSnapshot() OnlineSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	var snapshot OnlineSnapshot
	for _, conn := range s.sessions.Keys() {
		if !conn.alive || conn.revoked || !s.isCurrentSession(conn) {
			continue
		}
		if state := conn.authenticated; state.role == protocol.RoleViewer {
			snapshot.Viewers++
		} else if state.shareGeneration != "" {
			snapshot.Shares++
		}
	}
	return snapshot
}
