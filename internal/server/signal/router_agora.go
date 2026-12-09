package signal

import (
	"errors"

	"github.com/TNTcraftHIM/Piik/internal/server/agora"
	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
	"github.com/TNTcraftHIM/Piik/internal/server/route"
	"github.com/TNTcraftHIM/Piik/internal/server/sfu"
)

func agoraOperationAllowed(reason route.DemandReason) bool {
	switch reason {
	case route.DemandJoin, route.DemandEdgeUnavailable, route.DemandParentDeparted,
		route.DemandCapacityReduction, route.DemandSfuBootstrap, route.DemandPublicationAttach:
		return true
	default:
		return false
	}
}

func (r *router) effectiveRoutePolicy(policy protocol.RoutePolicy) protocol.RoutePolicy {
	if policy.AgoraRelay() && (r.sfu == nil || r.sfu.agora == nil || r.sfu.agora.Exhausted()) {
		policy.PeerOnly = true
		policy.SfuOnly = false
	}
	return policy
}

func (r *router) setRoutePolicy(roomID string, policy protocol.RoutePolicy) {
	rm, _ := r.rooms.Get(roomID)
	if rm == nil || rm.controller == nil {
		return
	}
	r.releaseResources(rm.controller.SetRoutePolicy(policy, r.now()))
	for peerID, settings := range rm.endpointSettings.All() {
		if settings.preference != "" && !rm.controller.AllowsViewerRoutePreference(settings.preference) {
			settings.preference = protocol.ViewerRouteAuto
			rm.endpointSettings.Set(peerID, settings)
			r.sendViewerRoutePreference(roomID, peerID, true)
		}
	}
}

func (r *router) updateRoutePolicy(roomID string, policy protocol.RoutePolicy) {
	rm, _ := r.rooms.Get(roomID)
	if rm == nil || rm.controller == nil {
		return
	}
	r.setRoutePolicy(roomID, policy)
	r.broadcastActive(roomID, rm)
	r.requestPump(roomID)
}

func (r *router) agoraShare(roomID string) bool {
	return r.hooks.routePolicy != nil && r.hooks.routePolicy(roomID).AgoraRelay()
}

func (r *router) agoraLevel(roomID string) agora.Level {
	if r.hooks.routePolicy(roomID).Relay == protocol.RelayAgoraRealtime {
		return agora.LevelRealtime
	}
	return agora.LevelEconomy
}

func (r *router) agoraCarries(fence sfu.ResourceFence, connectionID string) bool {
	return r.sfu != nil && r.sfu.agora != nil && r.sfu.agora.Carries(fence, connectionID)
}

func (r *router) agoraSubscribed(fence sfu.SubscriptionFence, connectionID string) bool {
	return r.sfu != nil && r.sfu.agora != nil && r.sfu.agora.Subscribed(fence, connectionID)
}

func (r *router) agoraHost(roomID string, fence sfu.ResourceFence, connectionID string) (*protocol.AgoraConfig, error) {
	return r.sfu.agora.Host(fence, connectionID, r.agoraLevel(roomID))
}

func (r *router) agoraViewer(fence sfu.SubscriptionFence, connectionID string) (*protocol.AgoraConfig, error) {
	config, err := r.sfu.agora.Viewer(fence, connectionID)
	if config == nil && err == nil {
		return nil, errors.New("Agora publication is unavailable")
	}
	return config, err
}

func (r *router) agoraRenewal(roomID, peerID string, role protocol.Role, fence sfu.ResourceFence, hostConnectionID, logicalConnectionID, connectionID string) (*protocol.AgoraConfig, bool) {
	subscription := sfu.SubscriptionFence{ResourceFence: fence, ViewerPeerID: peerID, ConnectionID: logicalConnectionID}
	if !r.agoraShare(roomID) && !r.agoraCarries(fence, hostConnectionID) &&
		(role == protocol.RoleHost || !r.agoraSubscribed(subscription, connectionID)) {
		return nil, true
	}
	if r.sfu.agora == nil {
		return nil, false
	}
	var config *protocol.AgoraConfig
	var err error
	if role == protocol.RoleHost {
		config, err = r.sfu.agora.RenewHost(fence, connectionID)
	} else {
		config, err = r.sfu.agora.RenewViewer(subscription, connectionID)
	}
	if errors.Is(err, agora.ErrExhausted) {
		r.triggerAgoraExhausted()
	}
	return config, err == nil && config != nil
}

func (r *router) triggerAgoraExhausted() {
	if r.hooks.agoraExhausted != nil {
		r.hooks.agoraExhausted()
	}
}

func (r *router) agoraPreparationRejected(err error) prepareResult {
	if errors.Is(err, agora.ErrExhausted) {
		r.triggerAgoraExhausted()
		return denied(route.RejectionStale)
	}
	return denied(route.RejectionCandidateFailed)
}

// applyAgoraExhaustion runs under signaling authority. Retire video before
// repumping so neither endpoint can refresh a spent Agora connection.
func (r *router) applyAgoraExhaustion(roomID string) {
	rm, _ := r.rooms.Get(roomID)
	if rm == nil || rm.controller == nil {
		return
	}
	controller := rm.controller
	effective := r.hooks.routePolicy(roomID)
	effective.PeerOnly = true
	effective.SfuOnly = false
	r.setRoutePolicy(roomID, effective)
	if publication := controller.Publication(); publication != nil && publication.Resource != nil &&
		r.agoraCarries(resourceFence(publication.Resource), publication.ConnectionID) {
		guard := route.PublicationGuard{HostSessionID: publication.HostSessionID, RouteRevision: controller.Revision(),
			Generation: publication.Generation, ConnectionID: publication.ConnectionID}
		controller.InvalidateHostPublication(guard, r.nowPtr())
		if rm.roomMedia {
			r.retireAgoraRoomVideo(roomID, rm)
		} else {
			r.releaseResources(controller.RetireHostPublication(guard))
		}
	}
	r.broadcastActive(roomID, rm)
	r.requestPump(roomID)
}

// A retained room publication can still serve voice after its last video
// subscription leaves. Retire the Agora picture independently in that case.
func (r *router) retireIdleAgoraVideo(roomID string, rm *roomRuntime) {
	if !rm.roomMedia || r.sfu == nil || r.sfu.agora == nil {
		return
	}
	snapshot := rm.controller.Snapshot()
	pub := snapshot.HostPublication
	if pub == nil || pub.Resource == nil || !r.agoraCarries(resourceFence(pub.Resource), pub.ConnectionID) {
		return
	}
	if op := snapshot.Operation; op != nil && op.Current != nil && op.Current.Tuple.Kind == route.UpstreamSfu {
		return
	}
	for _, edge := range snapshot.UpstreamByViewer.All() {
		if edge.PhysicalActive && edge.Kind == route.UpstreamSfu && edge.Resource != nil &&
			r.agoraSubscribed(subscriptionFence(edge.Resource), edge.VideoConnectionID) {
			return
		}
	}
	r.retireAgoraRoomVideo(roomID, rm)
}

func (r *router) retireAgoraRoomVideo(roomID string, rm *roomRuntime) {
	r.retireRoomVideo(roomID, rm)
	r.releaseResources(rm.controller.RetireHostVideo(opaqueID(), r.now()))
}

// A failed room video attachment borrows the logical SFU edge. Release only
// the candidate's picture subscription when the controller settles it.
func (r *router) retireSettledAgoraAttachment(rm *roomRuntime) {
	pending := rm.pendingMedia
	if pending == nil || pending.agoraAttachment == nil {
		return
	}
	snapshot := rm.controller.Snapshot()
	if op := snapshot.Operation; op != nil && op.Current != nil && op.Current.ConnectionID == pending.connectionID {
		return
	}
	fence := *pending.agoraAttachment
	pending.agoraAttachment = nil
	edge, ok := snapshot.UpstreamByViewer.Get(fence.ViewerPeerID)
	if !ok || !edge.PhysicalActive || edge.VideoConnectionID != pending.connectionID {
		r.sfu.agora.RetireSubscription(fence, pending.connectionID)
	}
}

// rejectAgoraPublication immediately fails or retires an Agora publication
// whose reported picture exceeds the 1080p billing ceiling.
func (r *router) rejectAgoraPublication(participant authenticatedRouteParticipant, message protocol.SfuSignalMessage) {
	rm, _ := r.rooms.Get(participant.roomID)
	if rm == nil || rm.controller == nil {
		return
	}
	r.debug(participant.roomID, "agora-publication-rejected",
		"reason", "picture-too-large", "revision", int64(message.Revision))
	controller := rm.controller
	snapshot := controller.Snapshot()
	publication := snapshot.HostPublication
	operation := snapshot.Operation

	if rm.roomMedia && publication != nil && publication.PhysicalActive &&
		publication.Generation == message.PublicationGeneration && publication.ConnectionID == message.ConnectionID &&
		publication.HostSessionID == participant.sessionID &&
		operation != nil && operation.Current != nil && operation.Reason == route.DemandPublicationAttach &&
		operation.Current.Tuple.Kind == route.UpstreamSfu &&
		!r.sfu.media.HasPublication(resourceFence(publication.Resource), publication.ConnectionID) {
		r.retireRoomVideo(participant.roomID, rm)
		controller.SetHostVideoConnectionID(opaqueID())
		settled := controller.CandidateFailed(route.CandidateGuard{
			ChildPeerID: operation.ChildPeerID, ChildSessionID: operation.ChildSessionID,
			Revision: operation.Current.Revision, ConnectionID: operation.Current.ConnectionID,
		}, r.now())
		r.releaseResources(settled.Released)
		r.broadcastActive(participant.roomID, rm)
		r.sendRouteFailures(participant.roomID, settled.FailedPeerIDs, controller.Revision())
		r.requestPump(participant.roomID)
		return
	}

	if publication != nil && publication.PhysicalActive &&
		publication.Generation == message.PublicationGeneration && publication.ConnectionID == message.ConnectionID &&
		publication.HostSessionID == participant.sessionID {
		guard := route.PublicationGuard{
			HostSessionID: participant.sessionID,
			RouteRevision: snapshot.Revision,
			Generation:    publication.Generation,
			ConnectionID:  publication.ConnectionID,
		}
		controller.InvalidateHostPublication(guard, r.nowPtr())
		if rm.roomMedia {
			r.retireAgoraRoomVideo(participant.roomID, rm)
		} else {
			r.releaseResources(controller.RetireHostPublication(guard))
		}
		r.broadcastActive(participant.roomID, rm)
		r.requestPump(participant.roomID)
		return
	}

	if operation != nil && operation.Current != nil &&
		operation.Current.Tuple.Kind == route.UpstreamSfu &&
		operation.Current.Tuple.Publication != route.PublicationReuse &&
		operation.Current.Revision == int64(message.Revision) &&
		message.ConnectionID == message.PublicationGeneration {
		before := snapshot.Revision
		settled := controller.CandidateFailed(route.CandidateGuard{
			ChildPeerID: operation.ChildPeerID, ChildSessionID: operation.ChildSessionID,
			Revision: operation.Current.Revision, ConnectionID: operation.Current.ConnectionID,
		}, r.now())
		r.releaseResources(settled.Released)
		if controller.Revision() != before {
			r.broadcastActive(participant.roomID, rm)
		}
		r.sendRouteFailures(participant.roomID, settled.FailedPeerIDs, controller.Revision())
		r.requestPump(participant.roomID)
	}
}
