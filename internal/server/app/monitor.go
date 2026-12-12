package app

import (
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/agora"
	"github.com/TNTcraftHIM/Piik/internal/server/monitor"
)

// The relay serializes this observer with the meter and supplies its Beijing
// billing month in each snapshot.
func observeAgoraQuota(record func(monitor.Event)) func(agora.Snapshot, time.Time) {
	type quotaEvents struct{ low, exhausted bool }
	months := make(map[string]quotaEvents)
	return func(usage agora.Snapshot, now time.Time) {
		if usage.Unavailable || usage.BudgetSeconds <= 0 {
			return
		}
		observed := months[usage.Month]
		if !observed.low && usage.UsedSeconds > 0.9*usage.BudgetSeconds {
			record(monitor.Event{Type: monitor.AgoraQuotaLow, TSMS: now.UnixMilli(), UsedSeconds: usage.UsedSeconds, BudgetSeconds: usage.BudgetSeconds})
			observed.low = true
		}
		if !observed.exhausted && usage.Exhausted {
			record(monitor.Event{Type: monitor.AgoraQuotaExhausted, TSMS: now.UnixMilli(), UsedSeconds: usage.UsedSeconds, BudgetSeconds: usage.BudgetSeconds})
			observed.exhausted = true
		}
		if observed.low || observed.exhausted {
			months[usage.Month] = observed
		}
	}
}
