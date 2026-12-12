// Package monitor records site sharing and health observations in a dedicated SQLite database.
package monitor

import (
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
)

type EventType string

const (
	HostShareStarted       EventType = "host_share_started"
	HostShareStopped       EventType = "host_share_stopped"
	HostShareFailed        EventType = "host_share_failed"
	ViewerWatchSucceeded   EventType = "viewer_watch_succeeded"
	ViewerWatchFailed      EventType = "viewer_watch_failed"
	ViewerAbandoned        EventType = "viewer_abandoned"
	ViewerWatchInterrupted EventType = "viewer_watch_interrupted"
	ViewerWatchRecovered   EventType = "viewer_watch_recovered"
	ViewerWatchLost        EventType = "viewer_watch_lost"
	AgoraQuotaLow          EventType = "agora_quota_low"
	AgoraQuotaExhausted    EventType = "agora_quota_exhausted"
	DebugReportSaved       EventType = "debug_report_saved"
)

// FailureRef ties a one-use diagnostic grant to the exact failure that
// requested it. Publication ordinals alone can repeat across Server runs.
type FailureRef struct {
	TSMS                int64
	Type                EventType
	ShareSeq, ViewerSeq int64
}

// Event is a sanitized observation. TSMS is Unix milliseconds. ShareSeq and
// ViewerSeq are local ordinals. AttemptedRoutes is a comma-separated list.
// RoutePolicy and Reason are optional short codes supplied by the producer.
type Event struct {
	TSMS                       int64
	Type                       EventType
	RoomID                     string
	ShareSeq                   int64
	ViewerSeq                  int64
	CaptureMode                string
	RoutePolicy                string
	RouteKind                  string
	AttemptedRoutes            string
	Reason                     string
	DurationMS                 int64
	ReportFilename             string
	ReportFor                  FailureRef
	UsedSeconds, BudgetSeconds float64
}

const (
	maxTimestampMS = 253402300799999 // End of year 9999, the last four-digit year.
	maxSequence    = 1<<31 - 1
	maxDurationMS  = int64(366 * 24 * time.Hour / time.Millisecond)
)

var shortCode = regexp.MustCompile(`^[A-Za-z0-9_-]{0,48}$`)

func (e Event) valid() bool {
	roomOptional := false
	switch e.Type {
	case HostShareStarted, HostShareStopped, HostShareFailed,
		ViewerWatchSucceeded, ViewerWatchFailed, ViewerAbandoned, ViewerWatchInterrupted,
		ViewerWatchRecovered, ViewerWatchLost, DebugReportSaved:
	case AgoraQuotaLow, AgoraQuotaExhausted:
		roomOptional = true
	default:
		return false
	}
	if e.CaptureMode != "" && !protocol.ValidCaptureMode(e.CaptureMode) {
		return false
	}
	if e.TSMS < 0 || e.TSMS > maxTimestampMS || e.ShareSeq < 0 || e.ShareSeq > maxSequence ||
		e.ViewerSeq < 0 || e.ViewerSeq > maxSequence || e.DurationMS < 0 || e.DurationMS > maxDurationMS ||
		(!protocol.ValidRoomCode(e.RoomID) && !(roomOptional && e.RoomID == "")) ||
		(e.RouteKind != "" && !validRouteKind(e.RouteKind)) ||
		!shortCode.MatchString(e.Reason) || !shortCode.MatchString(e.RoutePolicy) {
		return false
	}
	if e.UsedSeconds < 0 || e.BudgetSeconds < 0 || math.IsNaN(e.UsedSeconds) || math.IsNaN(e.BudgetSeconds) || math.IsInf(e.UsedSeconds, 0) || math.IsInf(e.BudgetSeconds, 0) {
		return false
	}
	if ref := e.ReportFor; ref != (FailureRef{}) && (e.Type != DebugReportSaved || e.ReportFilename == "" || e.Reason != "viewer-auto" || ref.ViewerSeq <= 0 || ref.ShareSeq <= 0 ||
		(ref.Type != ViewerWatchFailed && ref.Type != ViewerWatchLost)) {
		return false
	}
	if e.ReportFilename != "" && (len(e.ReportFilename) > 128 ||
		!protocol.DebugReportFilenamePattern.MatchString(e.ReportFilename)) {
		return false
	}
	if e.AttemptedRoutes != "" {
		const maxRoutes = 8
		if len(e.AttemptedRoutes) > maxRoutes*len("direct")+maxRoutes-1 ||
			strings.Count(e.AttemptedRoutes, ",") >= maxRoutes {
			return false
		}
		for route := range strings.SplitSeq(e.AttemptedRoutes, ",") {
			if !validRouteKind(route) {
				return false
			}
		}
	}
	return true
}

func validRouteKind(kind string) bool {
	switch kind {
	case "direct", "relay", "sfu", "agora":
		return true
	default:
		return false
	}
}
