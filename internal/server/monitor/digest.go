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
		message, err := r.store.digest(ctx, next)
		if err != nil {
			if ctx.Err() == nil {
				r.logger.Warn("Monitor could not read the daily digest")
			}
			continue
		}
		r.alerts.send(message)
	}
}

func (s *store) digest(ctx context.Context, at time.Time) (notification, error) {
	window := Window{StartMS: midnight(at).UnixMilli(), EndMS: at.UnixMilli()}
	tx, err := s.read.BeginTx(ctx, nil)
	if err != nil {
		return notification{}, err
	}
	defer tx.Rollback()
	rollups, err := readRollups(ctx, tx, window, 1)
	if err != nil {
		return notification{}, err
	}
	message := notification{kind: "digest", title: "分享日报", body: "今天没有分享", level: "active", relayType: "info"}
	total := rollups[0]
	if total.starts == 0 {
		return message, nil
	}
	failures, err := readFailures(ctx, tx, window, 10)
	if err != nil {
		return notification{}, err
	}
	var failedDeliveries int64
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM monitor_alert_deliveries WHERE status = 'failed' AND ts_ms >= ? AND ts_ms < ?`,
		window.StartMS, window.EndMS).Scan(&failedDeliveries)
	if err != nil {
		return notification{}, err
	}
	var body strings.Builder
	fmt.Fprintf(&body, "时间：%s\n分享场次：%d\n首次观看：成功 %d 次，失败 %d 次，放弃 %d 次\n",
		beijingTime(window.EndMS), total.starts, total.WatchSuccess, total.WatchFail, total.WatchAbandoned)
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
	for _, failure := range failures {
		title := "观看失败"
		if failure.EventType == ViewerWatchLost {
			title = "观看中断未恢复"
		}
		fmt.Fprintf(&body, "\n\n%s\n%s", title, failureText(failure.TimestampMS, failure.Room, failure.ViewerSeq,
			failure.RoutePolicy, failure.Reason, failure.AttemptedRoutes, failure.DurationMS))
	}
	message.body = body.String()
	return message, nil
}
