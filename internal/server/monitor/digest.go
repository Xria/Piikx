package monitor

import (
	"context"
	"fmt"
	"strings"
	"time"
)

func nextDigest(now time.Time, at time.Duration) time.Time {
	next := midnight(now).Add(at)
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	return next
}

func (r *Recorder) runDigest(at time.Duration) {
	ctx := r.alerts.ctx
	for {
		next := nextDigest(time.Now(), at)
		if !waitForRetry(ctx, time.Until(next)) {
			return
		}
		if late := time.Since(next); late < 0 || late >= time.Minute {
			continue
		}
		// The writer owns the flush. A buffered result lets it complete even
		// if shutdown cancels the digest while the flush is in progress.
		flushed := make(chan error, 1)
		select {
		case <-ctx.Done():
			return
		case r.flushes <- flushed:
		}
		select {
		case <-ctx.Done():
			return
		case err := <-flushed:
			if err != nil {
				r.logger.Warn("Monitor digest could not flush events")
			}
		}
		message, err := r.digest(ctx, next)
		if err != nil {
			if ctx.Err() == nil {
				r.logger.Warn("Monitor could not read the daily digest")
			}
			continue
		}
		r.alerts.send(message)
	}
}

func (r *Recorder) digest(ctx context.Context, at time.Time) (notification, error) {
	window := Window{StartMS: at.Add(-24 * time.Hour).UnixMilli(), EndMS: at.UnixMilli()}
	full := window
	full.EndMS = hourStart(at)
	if full.EndMS != window.EndMS {
		full.StartMS = full.EndMS - (23 * time.Hour).Milliseconds()
	}
	tx, err := r.store.read.BeginTx(ctx, nil)
	if err != nil {
		return notification{}, err
	}
	defer tx.Rollback()
	health, err := r.healthDigest(ctx, tx, window, full)
	if err != nil {
		return notification{}, err
	}
	// Whole hours use the durable counters. Read only the two partial hours
	// from detail so HH:MM schedules never omit or repeat a boundary event.
	rollups, err := readRollups(ctx, tx, full, 1)
	if err != nil {
		return notification{}, err
	}
	message := notification{kind: "digest", title: "分享日报", body: "过去 24 小时没有分享", level: "active", relayType: "info"}
	total := rollups[0]
	if full.EndMS != window.EndMS {
		rows, err := tx.QueryContext(ctx, `SELECT event_type,duration_ms,route_kind,dropped_count FROM monitor_events
WHERE (ts_ms>=? AND ts_ms<?) OR (ts_ms>=? AND ts_ms<?)`, window.StartMS, full.StartMS, full.EndMS, window.EndMS)
		if err != nil {
			return notification{}, err
		}
		defer rows.Close()
		for rows.Next() {
			var e Event
			var lost int64
			if err := rows.Scan(&e.Type, &e.DurationMS, &e.RouteKind, &lost); err != nil {
				return notification{}, err
			}
			total.add(e)
			total.dropped += lost
		}
		if err := rows.Err(); err != nil {
			return notification{}, err
		}
	}
	var failedDeliveries int64
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM monitor_alert_deliveries WHERE status = 'failed' AND ts_ms >= ? AND ts_ms < ?`,
		window.StartMS, window.EndMS).Scan(&failedDeliveries)
	if err != nil {
		return notification{}, err
	}
	if total == (rollup{}) && failedDeliveries == 0 {
		message.body += health
		return message, nil
	}
	failures, err := readFailures(ctx, tx, window, 10)
	if err != nil {
		return notification{}, err
	}
	var body strings.Builder
	fmt.Fprintf(&body, "统计时段：%s 至 %s\n新开分享场次：%d\n首次观看：成功 %d 次，失败 %d 次，放弃 %d 次\n",
		beijingTime(window.StartMS), beijingTime(window.EndMS), total.ShareStarts, total.WatchSuccess, total.WatchFail, total.WatchAbandoned)
	samples := total.WatchSuccess + total.WatchFail
	if rate := ratio(total.WatchSuccess, samples); rate != nil {
		fmt.Fprintf(&body, "成功率：%.1f%%（%d 个样本）\n", *rate*100, samples)
	} else {
		body.WriteString("成功率：暂无（0 个样本）\n")
	}
	if firstFrame := total.firstFrame(); firstFrame.P50MS != nil {
		if firstFrame.P50AboveMax {
			body.WriteString("首帧约中位数：超过 60 秒\n")
		} else {
			fmt.Fprintf(&body, "首帧约中位数：%.1f 秒\n", float64(*firstFrame.P50MS)/1000)
		}
	}
	fmt.Fprintf(&body, "中断：%d 次，已恢复 %d 次，未恢复 %d 次\n丢弃事件：%d 条，投递失败：%d 次",
		total.Interrupted, total.Recovered, total.Lost, total.dropped, failedDeliveries)
	if total.HostFailures > 0 {
		fmt.Fprintf(&body, "\n开播失败：%d 次", total.HostFailures)
	}
	body.WriteString(health)
	for _, failure := range failures {
		fmt.Fprintf(&body, "\n\n%s\n%s", failureTitle(failure.EventType), failureText(failure.EventType, failure.TimestampMS, failure.Room, failure.ViewerSeq,
			failure.RoutePolicy, failure.Reason, failure.AttemptedRoutes, failure.DurationMS))
	}
	message.body = body.String()
	return message, nil
}
