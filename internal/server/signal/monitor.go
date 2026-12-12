package signal

import (
	"strings"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/monitor"
	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
	"github.com/TNTcraftHIM/Piik/internal/server/route"
)

// The share record owns this observation for one publication generation.
// Viewer identifiers stay in memory under Server.mu.
type shareObservation struct {
	hostGrace     *graceTimer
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

func (s *Server) monitorShareFailure(sess *session, message protocol.ShareStartFailureMessage) {
	if s.monitor == nil || sess.shareFailureCount >= 20 {
		return
	}
	now := s.now()
	if now < sess.nextShareFailureAtMs {
		return
	}
	sess.nextShareFailureAtMs = now + (10 * time.Second).Milliseconds()
	sess.shareFailureCount++
	s.monitor(monitor.Event{Type: monitor.HostShareFailed, TSMS: now, RoomID: sess.authenticated.roomID,
		Reason: message.Category, CaptureMode: message.CaptureMode})
}

func (s *Server) monitorShareStarted(roomID, captureMode string) {
	if s.monitor == nil {
		return
	}
	share := s.shares[roomID]
	if share.monitorShare != nil {
		if timer := share.monitorShare.hostGrace; timer != nil {
			timer.stop()
			share.monitorShare.hostGrace = nil
		}
		return
	}
	now := s.now()
	share.monitorSeq++
	share.monitorShare = &shareObservation{startedAtMs: now, viewers: make(map[string]*watchObservation)}
	s.shares[roomID] = share
	s.monitor(monitor.Event{Type: monitor.HostShareStarted, TSMS: now, RoomID: roomID,
		ShareSeq: share.monitorSeq, CaptureMode: captureMode, RoutePolicy: monitoredRoutePolicy(s.routePolicyOf(roomID))})
}

// An interrupted signaling connection can resume the same publication.
// Expiry closes only the observation, never the room or its media.
func (s *Server) monitorHostDisconnected(roomID string) {
	observation := s.shares[roomID].monitorShare
	if observation == nil {
		return
	}
	timer := &graceTimer{disconnectedAtMs: s.now()}
	observation.hostGrace = timer
	timer.stop = s.afterFunc(defaultViewerDisconnectGraceMs*time.Millisecond, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if current := s.shares[roomID].monitorShare; current == observation && current.hostGrace == timer {
			s.monitorShareStopped(roomID)
		}
	})
}

func (s *Server) monitorShareStopped(roomID string) {
	share := s.shares[roomID]
	if share.monitorShare == nil {
		return
	}
	now := s.now()
	if timer := share.monitorShare.hostGrace; timer != nil {
		timer.stop()
		now = timer.disconnectedAtMs
	}
	for peerID, watch := range share.monitorShare.viewers {
		if watch.state == watchWaiting {
			leftAt := now
			if timer := s.viewerGraceTimers[viewerKey(roomID, peerID)]; timer != nil {
				leftAt = min(leftAt, timer.disconnectedAtMs)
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
	if timer := observation.hostGrace; timer != nil {
		now = min(now, timer.disconnectedAtMs)
	}
	if watch := observation.viewers[peerID]; watch != nil && watch.state == watchWaiting {
		s.recordWatch(roomID, watch, monitor.ViewerAbandoned, now, "", "")
	}
	delete(observation.viewers, peerID)
}

func (s *Server) monitorRouteFailure(roomID, peerID, reason string) {
	if observation := s.shares[roomID].monitorShare; observation != nil && observation.hostGrace == nil {
		if watch := observation.viewers[peerID]; watch != nil && watch.state == watchInterrupted {
			watch.state = watchLost
			s.recordWatchFailure(roomID, peerID, watch, monitor.ViewerWatchLost, reason)
			return
		}
	}
	s.monitorFirstWatchFailure(roomID, peerID, reason)
}

func (s *Server) monitorFirstWatchFailure(roomID, peerID, reason string) {
	if observation := s.shares[roomID].monitorShare; observation != nil && observation.hostGrace == nil {
		if watch := observation.viewers[peerID]; watch != nil && watch.state == watchWaiting {
			watch.state = watchFailed
			s.recordWatchFailure(roomID, peerID, watch, monitor.ViewerWatchFailed, reason)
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
	case monitor.ViewerWatchSucceeded, monitor.ViewerWatchFailed, monitor.ViewerWatchLost:
		event.RoutePolicy = monitoredRoutePolicy(s.routePolicyOf(roomID))
		event.AttemptedRoutes = strings.Join(watch.attempts, ",")
	}
	s.monitor(event)
}

func (s *Server) recordWatchFailure(roomID, peerID string, watch *watchObservation, eventType monitor.EventType, reason string) {
	now := s.now()
	s.recordWatch(roomID, watch, eventType, now, "", reason)
	watch.attempts = nil
	s.collectFailedViewerReport(roomID, peerID, monitor.FailureRef{TSMS: now, Type: eventType, ShareSeq: s.shares[roomID].monitorSeq, ViewerSeq: watch.seq})
}

type shareRouteObserver struct {
	server  *Server
	roomID  string
	runtime *roomRuntime
}

// Start waiting at admission or publication, before the serial route pump
// can spend time on other Viewers. Paused and voice-only rooms have no demand.
func (s *Server) monitorWaitingViewers(roomID string) {
	if s.shares[roomID].monitorShare == nil {
		return
	}
	now := s.now()
	for _, v := range s.store.GetConnectedViewers(roomID) {
		s.monitorViewerDemand(roomID, v.PeerID, now)
	}
}

func (s *Server) monitorViewerDemand(roomID, peerID string, nowMs int64) *watchObservation {
	share := s.shares[roomID]
	observation := share.monitorShare
	if observation == nil || observation.hostGrace != nil || share.pausedGeneration != "" {
		return nil
	}
	if watch := observation.viewers[peerID]; watch != nil {
		return watch
	}
	observation.nextViewerSeq++
	watch := &watchObservation{seq: observation.nextViewerSeq, startedAtMs: nowMs}
	observation.viewers[peerID] = watch
	// A Host can reauthenticate after the observation expired without
	// replacing the underlying publication. Already proven pictures need
	// neither a synthetic first frame nor a new wait for one.
	if rm, _ := s.router.rooms.Get(roomID); rm != nil && rm.controller != nil && rm.controller.SourceVideoReady(peerID) {
		snapshot := rm.controller.Snapshot()
		if edge, ok := snapshot.UpstreamByViewer.Get(peerID); ok && (!snapshot.RoomMedia || snapshot.VideoGeneration == share.generation) {
			watch.state = watchPlaying
			observer := shareRouteObserver{server: s, roomID: roomID, runtime: rm}
			watch.routeKind = observer.routeKind(route.CandidateTuple{Kind: edge.Kind, ParentPeerID: edge.ParentPeerID})
			return watch
		}
	}
	if failure := share.receiveFailures[peerID]; failure != "" {
		s.monitorFirstWatchFailure(roomID, peerID, string(failure))
	}
	return watch
}

func (o shareRouteObserver) VideoDemand(peerID string, reason route.DemandReason, usable bool, nowMs int64) {
	watch := o.server.monitorViewerDemand(o.roomID, peerID, nowMs)
	if watch == nil || watch.state != watchPlaying || usable {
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
	if observation := o.server.shares[o.roomID].monitorShare; observation != nil && observation.hostGrace == nil {
		watch := observation.viewers[peerID]
		if watch == nil || (watch.state != watchWaiting && watch.state != watchInterrupted) {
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
	if observation == nil || observation.hostGrace != nil {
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
	// A later retry after watchFailed starts playback without changing the first outcome.
	switch watch.state {
	case watchWaiting:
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
