package route

import "github.com/TNTcraftHIM/Piik/internal/server/protocol"

// SetRoutePolicy applies the server-validated policy for a new share to the
// retained room controller. Existing routes stay physical while the ordinary
// operation proves their replacement; disallowed routes cannot attach video.
func (c *Controller) SetRoutePolicy(policy protocol.RoutePolicy, nowMs int64) []*Resource {
	sfuEnabled := !policy.PeerOnly || c.siteSfuOnly
	sfuOnly := c.siteSfuOnly || (sfuEnabled && policy.SfuOnly)
	qualityConvergence := policy.TopologyOptimization && !sfuOnly
	natPrediction := policy.NatPrediction && !sfuOnly
	if c.sfuEnabled == sfuEnabled && c.sfuOnly == sfuOnly &&
		c.qualityConvergenceEnabled == qualityConvergence && c.natPredictionEnabled == natPrediction {
		return nil
	}
	released := c.abortOperation(&nowMs, RejectionAborted)
	c.sfuEnabled, c.sfuOnly = sfuEnabled, sfuOnly
	c.qualityConvergenceEnabled, c.natPredictionEnabled = qualityConvergence, natPrediction
	for _, current := range c.participants.Values() {
		if current.role != protocol.RoleViewer {
			continue
		}
		if !c.AllowsViewerRoutePreference(current.routePreference) {
			current.routePreference = protocol.ViewerRouteAuto
		}
		current.consumedCandidateOpportunities.Clear()
		current.availabilityExhausted = false
		current.bootstrapFailureReported = false
		current.sfuFirstAtNextRoute = false
	}
	c.directContinuations.Clear()
	c.sfuBootstrapIntent = nil
	c.consumedSfuBootstrapOpportunities.Clear()
	c.rootConvergenceRootPeerID = ""
	clear(c.qualityObservations)
	clear(c.qualityBaselinesPending)
	clear(c.senderQualityObservations)
	clear(c.senderQualityBaselines)
	clear(c.senderQualityRegenerationBlocks)
	c.sfuPublisherQualityObservation = nil
	c.touchFacts()
	return released
}
