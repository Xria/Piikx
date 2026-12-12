package monitor

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/diagnostics"
)

func (probe Probe) certificateCheck() string {
	if probe == ExternalProbe {
		return "cert_external"
	}
	return "cert_file"
}

func digestLocalTime(ms int64) string {
	return time.UnixMilli(ms).In(diagnostics.UTC8()).Format("01-02 15:04")
}

func (r *Recorder) healthDigest(ctx context.Context, tx *sql.Tx, window, full Window) (string, error) {
	probes, err := r.readProbes(tx, window.EndMS)
	if err != nil {
		return "", err
	}
	var body strings.Builder
	for _, probe := range []Probe{ExternalProbe, HostProbe} {
		p := probes[probe]
		if !p.Enabled {
			continue
		}
		if body.Len() == 0 {
			body.WriteString("\n\n站点健康（UTC+8")
			if full.EndMS != window.EndMS {
				fmt.Fprintf(&body, "，可用率 %s 至 %s", digestLocalTime(full.StartMS), digestLocalTime(full.EndMS))
			}
			body.WriteString("）")
		}
		var available, samples int64
		var cert, disk *float64
		err := tx.QueryRowContext(ctx, `WITH hours AS (
  SELECT * FROM monitor_health_hourly WHERE hour_ts_ms >= ? AND hour_ts_ms < ? AND probe = ?
)
SELECT COALESCE(sum(ok+warn), 0), COALESCE(sum(ok+warn+fail), 0),
  (SELECT value_min FROM hours WHERE check_name = ? AND value_min IS NOT NULL ORDER BY hour_ts_ms DESC LIMIT 1),
  (SELECT value_max FROM hours WHERE check_name = 'disk' AND value_max IS NOT NULL ORDER BY hour_ts_ms DESC LIMIT 1)
FROM hours WHERE check_name = ?`,
			full.StartMS, full.EndMS, probe, probe.certificateCheck(), probe.availabilityCheck()).Scan(&available, &samples, &cert, &disk)
		if err != nil {
			return "", err
		}
		// Prefer live readings even during backfill. Only history counts toward availability.
		for _, c := range p.Checks {
			if c.Value == nil || *c.CollectedAt < window.StartMS || *c.CollectedAt >= window.EndMS {
				continue
			}
			switch c.Name {
			case probe.certificateCheck():
				cert = c.Value
			case "disk":
				disk = c.Value
			}
		}
		if probe == ExternalProbe {
			body.WriteString("\n外部 HTTPS ")
		} else {
			body.WriteString("\n主机 Server ")
		}
		if rate := ratio(available, samples); rate != nil {
			fmt.Fprintf(&body, "%.2f%%（%d/%d）", *rate*100, available, samples)
		} else {
			body.WriteString("暂无样本")
		}
		if cert != nil {
			fmt.Fprintf(&body, " · 证书余 %.1f 天", *cert)
		}
		if disk != nil {
			fmt.Fprintf(&body, " · 磁盘 %.1f%%", *disk)
		}
		writeCoverage(&body, full, p, samples)
		if probe == ExternalProbe {
			rows, err := readLink(ctx, tx, full)
			if err != nil {
				return "", err
			}
			writeLinkDigest(&body, rows)
		}
	}
	if body.Len() == 0 {
		return "", nil
	}
	var failures, duration, warnings int64
	err = tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE level='fail'),
  COALESCE(sum(min(COALESCE(end_ms, ?), ?) - max(start_ms, ?)) FILTER (WHERE level='fail'), 0),
  count(*) FILTER (WHERE level='warn')
FROM monitor_health_incidents JOIN monitor_health_probes USING (probe)
WHERE start_ms < ? AND (end_ms IS NULL OR end_ms > ?)`,
		window.EndMS, window.EndMS, window.StartMS, window.EndMS, window.StartMS).Scan(&failures, &duration, &warnings)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&body, "\n故障 %d 次，共 %s · 警告 %d 次", failures, healthDuration(duration), warnings)
	return body.String(), nil
}

func writeCoverage(body *strings.Builder, window Window, p *ProbeOverview, samples int64) {
	start := max(window.StartMS, minuteOf(*p.EnabledAt))
	end := min(window.EndMS, *p.AcceptedThrough+minuteMS)
	if end <= start {
		body.WriteString(" · 历史待补录")
		return
	}
	if start > window.StartMS {
		fmt.Fprintf(body, " · 自 %s 启用", digestLocalTime(start))
	}
	if end < window.EndMS {
		fmt.Fprintf(body, " · 历史截至 %s", digestLocalTime(*p.AcceptedThrough))
	}
	// A minute missing just the availability check is also absent from its denominator.
	if missing := (end-start)/minuteMS - samples; missing > 0 {
		fmt.Fprintf(body, " · 缺测 %d 分钟", missing)
	}
}
