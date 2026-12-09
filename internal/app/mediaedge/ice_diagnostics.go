package mediaedge

import (
	"cmp"
	"context"
	"log/slog"
	"slices"

	"github.com/pion/webrtc/v4"
)

// A few local interfaces against a trickled remote set fit; one stuck
// connection still writes a bounded number of lines.
const maxLoggedICEPairs = 12

// logICEChecks records, before teardown, whether connectivity checks left and
// arrived on each candidate pair. It logs candidate types and counters only,
// never addresses, ports or credentials.
func logICEChecks(logger *slog.Logger, connection *webrtc.PeerConnection, attrs ...any) {
	if !logger.Enabled(context.Background(), slog.LevelDebug) {
		return
	}
	state := connection.ConnectionState()
	if state == webrtc.PeerConnectionStateClosed {
		// Pion has already released the agent that owned these counters.
		return
	}
	writeICEChecks(logger, state, connection.GetStats(), attrs...)
}

func writeICEChecks(logger *slog.Logger, state webrtc.PeerConnectionState, report webrtc.StatsReport, attrs ...any) {
	candidates := make(map[string]webrtc.ICECandidateStats)
	var pairs []webrtc.ICECandidatePairStats
	for _, entry := range report {
		switch stats := entry.(type) {
		case webrtc.ICECandidateStats:
			candidates[stats.ID] = stats
		case webrtc.ICECandidatePairStats:
			pairs = append(pairs, stats)
		}
	}
	slices.SortFunc(pairs, compareICEPairs)
	omitted := max(0, len(pairs)-maxLoggedICEPairs)

	summary := append([]any{"event", "media-ice-candidates"}, attrs...)
	summary = append(summary, "connectionState", state.String(),
		candidateCounts("local", webrtc.StatsTypeLocalCandidate, candidates),
		candidateCounts("remote", webrtc.StatsTypeRemoteCandidate, candidates),
		"pairs", len(pairs), "omittedPairs", omitted)
	logger.Debug("piik-client", summary...)

	for _, pair := range pairs[:len(pairs)-omitted] {
		local, remote := candidates[pair.LocalCandidateID], candidates[pair.RemoteCandidateID]
		line := append([]any{"event", "media-ice-pair"}, attrs...)
		line = append(line,
			"localType", candidateTypeName(local), "remoteType", candidateTypeName(remote),
			"protocol", local.Protocol, "state", string(pair.State), "nominated", pair.Nominated,
			"requestsSent", pair.RequestsSent, "requestsReceived", pair.RequestsReceived,
			"responsesSent", pair.ResponsesSent, "responsesReceived", pair.ResponsesReceived,
			"packetsReceived", pair.PacketsReceived, "bytesReceived", pair.BytesReceived)
		logger.Debug("piik-client", line...)
	}
}

func candidateCounts(name string, direction webrtc.StatsType, candidates map[string]webrtc.ICECandidateStats) slog.Attr {
	counts := make(map[webrtc.ICECandidateType]int)
	for _, candidate := range candidates {
		if candidate.Type == direction && !candidate.Deleted {
			counts[candidate.CandidateType]++
		}
	}
	return slog.Group(name,
		"host", counts[webrtc.ICECandidateTypeHost],
		"srflx", counts[webrtc.ICECandidateTypeSrflx],
		"prflx", counts[webrtc.ICECandidateTypePrflx],
		"relay", counts[webrtc.ICECandidateTypeRelay])
}

func candidateTypeName(candidate webrtc.ICECandidateStats) string {
	if candidate.ID == "" {
		return "unknown"
	}
	return candidate.CandidateType.String()
}

// Succeeded and nominated pairs lead, then pairs that heard from the peer.
func compareICEPairs(a, b webrtc.ICECandidatePairStats) int {
	return cmp.Or(
		trueFirst(a.State == webrtc.StatsICECandidatePairStateSucceeded, b.State == webrtc.StatsICECandidatePairStateSucceeded),
		trueFirst(a.Nominated, b.Nominated),
		cmp.Compare(b.RequestsReceived+b.ResponsesReceived, a.RequestsReceived+a.ResponsesReceived),
		cmp.Compare(b.RequestsSent, a.RequestsSent),
		cmp.Compare(a.ID, b.ID),
	)
}

func trueFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	default:
		return 1
	}
}
