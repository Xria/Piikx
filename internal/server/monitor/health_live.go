package monitor

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/diagnostics"
)

func (probe Probe) label() string {
	if probe == HostProbe {
		return "主机看门狗"
	}
	return "外部探测"
}

func (p probeProgress) fresh(at, now int64) bool {
	// Clock skew within the reporting window is admissible for history,
	// but a future sample cannot establish a heartbeat.
	return minuteOf(at) >= minuteOf(p.enabledAt) && minuteOf(at) > p.liveMinute && at <= now && now-at <= 2*minuteMS
}

func (p probeProgress) silence(now int64) int64 {
	return now - max(p.enabledAt, p.lastLiveAt)
}

func (p probeProgress) stale(probe Probe, now int64) bool {
	limit := 5 * minuteMS
	if probe == ExternalProbe {
		limit = 10 * minuteMS
	}
	return p.silence(now) > limit
}

func (r *Recorder) updateLive(tx *sql.Tx, probe Probe, p *probeProgress, sample healthSample, now int64) ([]notification, error) {
	states, err := readCheckStates(tx, probe, true)
	if err != nil {
		return nil, err
	}
	var alerts []notification
	notify := r.alerts != nil && r.alerts.ctx.Err() == nil
	if p.staleNotified && notify {
		alerts = append(alerts, notification{"probe_resumed", probe.label() + "恢复上报",
			"时间：" + beijingTime(now) + "\n停止上报时长：" + healthDuration(p.silence(now)), "active", "success"})
	}
	minute := minuteOf(sample.collectedAt)
	for _, definition := range probeChecks[probe] {
		name := definition.name
		check := sample.checks[name]
		before := states[name]
		if name == "stun_public" && sample.hasPorts() {
			states[name] = checkState{}
			continue
		}
		after := before.advance(probe, check.Status, sample.collectedAt, minute == p.liveMinute+minuteMS)
		// Link quality is evaluated last. A confirmed outage already has
		// its own notification, including HTTPS handled by Tokyo.
		if notify && before.level != after.level && !(name == "link" && hasOutage(states)) {
			if alert, send := liveNotification(probe, definition.label, check, before, &after, now); send {
				alerts = append(alerts, alert)
			}
		}
		if check.Status != "" {
			check.statusStart = after.statusStart
			sample.checks[name] = check
		}
		states[name] = after
	}
	p.liveMinute, p.lastLiveAt, p.staleNotified = minute, now, false
	return alerts, writeCheckStates(tx, probe, true, states)
}

func hasOutage(states map[string]checkState) bool {
	for _, state := range states {
		if state.level == "fail" {
			return true
		}
	}
	return false
}

func healthDuration(ms int64) string {
	return fmt.Sprintf("%d 分 %d 秒", ms/minuteMS, ms/1000%60)
}

func liveNotification(probe Probe, name string, c healthCheck, before checkState, after *checkState, now int64) (notification, bool) {
	body := probe.label() + "\n开始时间：" + beijingTime(after.start)
	switch after.level {
	case "warn":
		day := time.UnixMilli(now).In(diagnostics.UTC8()).Format("2006-01-02")
		if after.warnDay != day {
			after.warnDay = day
			if c.Name == "link" {
				return notification{"health_warn", "东京跨境线路质量下降", body + "\n连续多轮出现慢响应、超时、重试或上报未确认。可在监控页查看各端口和 HTTPS 的首试失败率。", "active", "warning"}, true
			}
			return notification{"health_warn", name + "警告", body + "\n原因：" + *c.Reason.ptr, "timeSensitive", "warning"}, true
		}
	case "fail":
		// Tokyo owns HTTPS failure and recovery, including when this Server is unreachable.
		if c.Name != "https" {
			after.failNotified = true
			return notification{"health_fail", name + "故障", body + "\n原因：" + *c.Reason.ptr, "timeSensitive", "failure"}, true
		}
	case "":
		if before.failNotified {
			return notification{"health_recovered", name + "恢复正常",
				probe.label() + "\n恢复时间：" + beijingTime(after.ok.start) + "\n中断时长：" + healthDuration(after.ok.start-before.start),
				"active", "success"}, true
		}
	}
	return notification{}, false
}

func (r *Recorder) checkStale(now int64) error {
	if r.alerts == nil || r.alerts.ctx.Err() != nil {
		return nil
	}
	tx, err := r.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var alerts []notification
	for probe := range probeChecks {
		p, err := readProgress(tx, probe)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if p.staleNotified || !p.stale(probe, now) {
			continue
		}
		if _, err := tx.Exec("UPDATE monitor_health_probes SET stale_notified=1 WHERE probe=?", probe); err != nil {
			return err
		}
		title := "主机看门狗停止上报"
		body := "时间：" + beijingTime(now) + "\n停止上报时长：" + healthDuration(p.silence(now))
		if probe == ExternalProbe {
			title = "外部探测中断"
			body += "\n可能是东京服务器或跨境链路的问题"
		}
		alerts = append(alerts, notification{"probe_stale", title, body, "timeSensitive", "failure"})
	}
	if len(alerts) == 0 {
		return nil
	}
	if err := commitMonitorWrite(tx, now); err != nil {
		return err
	}
	for _, alert := range alerts {
		r.alerts.send(alert)
	}
	return nil
}
