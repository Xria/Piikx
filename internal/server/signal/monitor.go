package signal

import (
	"strings"

	"github.com/TNTcraftHIM/Piik/internal/server/monitor"
	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
	"github.com/TNTcraftHIM/Piik/internal/server/route"
)

// The share record owns this observation for one publication generation.
// Viewer identifiers stay in memory under Server.mu.
type shareObservation struct {
	startedAtMs   int64
	nextViewerSeq int64
	viewers       map[string]*watchObservation
}

type watchState uint8

const (
	watchWaiting watchState = iota
	watchFailed
	watchPlaying
	watchInterrupted
	watchLost
)

type watchObservation struct {
	seq         int64
	state       watchState
	startedAtMs int64
	routeKind   string
	attempts    []string
}

func monitoredRoutePolicy(policy protocol.RoutePolicy) string {
	var code string
	switch {
	case policy.PeerOnly:
		code = "p2p-only"
	case policy.AgoraRelay() && policy.SfuOnly:
		code = policy.Relay + "-only"
	case policy.AgoraRelay():
		code = "p2p-" + policy.Relay
	case policy.SfuOnly:
		code = "sfu-only"
	default:
		code = "p2p-sfu"
	}
	if policy.TopologyOptimization {
		code += "-opt"
	}
	if policy.NatPrediction {
		code += "-nat"
	}
	return code
}

func (s *Server) monitorShareStarted(roomID string) {
	if s.monitor == nil {
		return
	}
	share := s.shares[roomID]
	if share.monitorShare != nil {
		return
	}
	now := s.now()
	share.monitorSeq++
	share.monitorShare = &shareObservation{startedAtMs: now, viewers: make(map[string]*watchObservation)}
	s.shares[roomID] = share
	s.monitor(monitor.Event{Type: monitor.HostShareStarted, TSMS: now, RoomID: roomID,
		ShareSeq: share.monitorSeq, RoutePolicy: monitoredRoutePolicy(s.routePolicyOf(roomID))})
}

func (s *Server) monitorShareStopped(roomID string) {
	share := s.shares[roomID]
	if share.monitorShare == nil {
		return
	}
	now := s.now()
	for peerID, watch := range share.monitorShare.viewers {
		if watch.state == watchWaiting {
			leftAt := now
			if timer := s.viewerGraceTimers[viewerKey(roomID, peerID)]; timer != nil {
				leftAt = timer.disconnectedAtMs
			}
			s.recordWatch(roomID, watch, monitor.ViewerAbandoned, leftAt, "", "")
		}
	}
	s.monitor(monitor.Event{Type: monitor.HostShareStopped, TSMS: now, RoomID: roomID,
		ShareSeq: share.monitorSeq, DurationMS: max(0, now-share.monitorShare.startedAtMs)})
	share.monitorShare = nil
	s.shares[roomID] = share
}

func (s *Server) monitorViewerLeft(roomID, peerID string, now int64) {
	observation := s.shares[roomID].monitorShare
	if observation == nil {
		return
	}
	if watch := observation.viewers[peerID]; watch != nil && watch.state == watchWaiting {
		s.recordWatch(roomID, watch, monitor.ViewerAbandoned, now, "", "")
	}
	delete(observation.viewers, peerID)
}

func (s *Server) monitorRouteFailure(roomID, peerID, reason string) {
	if observation := s.shares[roomID].monitorShare; observation != nil {
		if watch := observation.viewers[peerID]; watch != nil && watch.state == watchInterrupted {
			s.recordWatch(roomID, watch, monitor.ViewerWatchLost, s.now(), "", reason)
			watch.state = watchLost
			watch.attempts = nil
			s.collectFailedViewerReport(roomID, peerID)
			return
		}
	}
	s.monitorFirstWatchFailure(roomID, peerID, reason)
}

func (s *Server) monitorFirstWatchFailure(roomID, peerID, reason string) {
	if observation := s.shares[roomID].monitorShare; observation != nil {
		if watch := observation.viewers[peerID]; watch != nil && watch.state == watchWaiting {
			s.recordWatch(roomID, watch, monitor.ViewerWatchFailed, s.now(), "", reason)
			watch.state = watchFailed
			s.collectFailedViewerReport(roomID, peerID)
		}
	}
}

func (s *Server) recordWatch(roomID string, watch *watchObservation, eventType monitor.EventType, now int64, kind, reason string) {
	event := monitor.Event{Type: eventType, TSMS: now, RoomID: roomID,
		ShareSeq: s.shares[roomID].monitorSeq, ViewerSeq: watch.seq, RouteKind: kind, Reason: reason}
	if eventType != monitor.ViewerWatchInterrupted {
		event.DurationMS = max(0, now-watch.startedAtMs)
	}
	switch eventType {
	case monitor.ViewerWatchSucceeded:
		event.RoutePolicy = monitoredRoutePolicy(s.routePolicyOf(roomID))
		event.AttemptedRoutes = strings.Join(watch.attempts, ",")
	case monitor.ViewerWatchFailed, monitor.ViewerWatchLost:
		event.AttemptedRoutes = strings.Join(watch.attempts, ",")
	}
	s.monitor(event)
}

type shareRouteObserver struct {
	server  *Server
	roomID  string
	runtime *roomRuntime
}

func (o shareRouteObserver) VideoDemand(peerID string, reason route.DemandReason, usable bool, nowMs int64) {
	share := o.server.shares[o.roomID]
	observation := share.monitorShare
	if observation == nil {
		return
	}
	watch := observation.viewers[peerID]
	if watch == nil {
		observation.nextViewerSeq++
		watch := &watchObservation{seq: observation.nextViewerSeq, startedAtMs: nowMs}
		observation.viewers[peerID] = watch
		if failure := share.receiveFailures[peerID]; failure != "" {
			o.server.monitorFirstWatchFailure(o.roomID, peerID, string(failure))
		}
		return
	}
	if watch.state != watchPlaying || usable {
		return
	}
	switch reason {
	case route.DemandEdgeUnavailable, route.DemandParentDeparted, route.DemandCapacityReduction:
		watch.state = watchInterrupted
		watch.startedAtMs = nowMs
		o.server.recordWatch(o.roomID, watch, monitor.ViewerWatchInterrupted, nowMs, watch.routeKind, "")
	}
}

func (o shareRouteObserver) VideoAttempt(peerID string, tuple route.CandidateTuple) {
	if observation := o.server.shares[o.roomID].monitorShare; observation != nil {
		watch := observation.viewers[peerID]
		if watch == nil || watch.state == watchPlaying || watch.state == watchLost {
			return
		}
		kind := o.routeKind(tuple)
		count := len(watch.attempts)
		if count < 8 && (count == 0 || watch.attempts[count-1] != kind) {
			watch.attempts = append(watch.attempts, kind)
		}
	}
}

func (o shareRouteObserver) VideoCommit(peerID string, reason route.DemandReason, tuple route.CandidateTuple, nowMs int64) {
	observation := o.server.shares[o.roomID].monitorShare
	if observation == nil {
		return
	}
	watch := observation.viewers[peerID]
	if watch == nil || watch.state == watchLost {
		return
	}
	watch.routeKind = o.routeKind(tuple)
	switch reason {
	case route.DemandDirectConvergence, route.DemandQualityConvergence, route.DemandRootConvergence, route.DemandSfuBootstrap:
		// Track the current route kind for a later interruption.
		return
	}
	switch watch.state {
	case watchWaiting, watchFailed:
		o.server.recordWatch(o.roomID, watch, monitor.ViewerWatchSucceeded, nowMs, watch.routeKind, "")
	case watchInterrupted:
		o.server.recordWatch(o.roomID, watch, monitor.ViewerWatchRecovered, nowMs, watch.routeKind, "")
	}
	watch.state = watchPlaying
	watch.attempts = nil
}

func (o shareRouteObserver) routeKind(tuple route.CandidateTuple) string {
	if tuple.Kind == route.UpstreamSfu {
		if o.server.routePolicyOf(o.roomID).AgoraRelay() {
			return "agora"
		}
		return "sfu"
	}
	if tuple.ParentPeerID == o.runtime.hostPeerID {
		return "direct"
	}
	return "relay"
}
