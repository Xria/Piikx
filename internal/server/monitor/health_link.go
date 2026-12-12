package monitor

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

func attemptLimit(name string) int {
	switch name {
	case "https":
		return 2
	case "stun_3478", "stun_3479", "stun_3480":
		return 5
	}
	return 0
}

func (s healthSample) hasPorts() bool {
	for name := range s.checks {
		if attemptLimit(name) == 5 {
			return true
		}
	}
	return false
}

// A successful retry establishes reachability. Record the cost separately so
// two reachable minutes end an outage even when the link remains slow.
func (s healthSample) classifyLink() error {
	_, aggregate := s.checks["stun_public"]
	if aggregate && s.hasPorts() {
		return ErrHealthBatch
	}
	observed, lost, reason := false, false, ""
	for name, c := range s.checks {
		if c.Attempts.ptr == nil {
			continue
		}
		observed = true
		if c.Status == "fail" {
			if c.Reason.ptr != nil {
				switch *c.Reason.ptr {
				case "no_response", "timeout", "connect_failed":
					lost = true
				}
			}
			continue
		}
		if *c.Attempts.ptr > 1 {
			reason = "retry_ok"
		} else if c.Status == "warn" && reason == "" {
			reason = "slow"
		}
		if c.Status == "warn" {
			c.Status, c.Reason.ptr = "ok", nil
			s.checks[name] = c
		}
	}
	if lost {
		reason = "packet_loss"
	}
	if s.previousReportOK != nil && !*s.previousReportOK {
		reason = "report_unconfirmed"
	}
	if observed {
		quality := healthCheck{Name: "link", Status: "ok"}
		if reason != "" {
			quality.Status, quality.Reason.ptr = "warn", &reason
		}
		s.checks["link"] = quality
	}
	return nil
}

const linkSchema = `CREATE TABLE IF NOT EXISTS monitor_health_link_hourly (
 hour_ts_ms INTEGER NOT NULL,
 check_name TEXT NOT NULL,
 samples INTEGER NOT NULL, first_failed INTEGER NOT NULL,
 retried INTEGER NOT NULL, recovered INTEGER NOT NULL, retries INTEGER NOT NULL,
 PRIMARY KEY (hour_ts_ms, check_name)
) STRICT;`

type LinkCounters struct {
	Check       string `json:"check"`
	Samples     int64  `json:"samples"`
	FirstFailed int64  `json:"firstFailed"`
	Retried     int64  `json:"retried"`
	Recovered   int64  `json:"recovered"`
	Retries     int64  `json:"retries"`
}

// Called only for the acknowledged, non-duplicate history prefix. A retry
// success rate counts recovered checks, not individual packets.
func (s healthSample) storeLink(tx *sql.Tx, hour int64) error {
	add := func(bucket int64, name string, n int, failed bool) error {
		_, err := tx.Exec(`INSERT INTO monitor_health_link_hourly
 (hour_ts_ms, check_name, samples, first_failed, retried, recovered, retries)
 VALUES (?,?,1,?,?,?,?) ON CONFLICT(hour_ts_ms,check_name) DO UPDATE SET
 samples=samples+1, first_failed=first_failed+excluded.first_failed,
 retried=retried+excluded.retried, recovered=recovered+excluded.recovered,
 retries=retries+excluded.retries`, bucket, name, failed || n > 1, n > 1, n > 1 && !failed, n-1)
		return err
	}
	for _, c := range s.checks {
		if n := c.Attempts.ptr; n != nil {
			if err := add(hour, c.Name, *n, c.Status == "fail"); err != nil {
				return err
			}
		}
	}
	if ok := s.previousReportOK; ok != nil {
		return add(hourStart(time.UnixMilli(s.collectedAt-minuteMS)), "report", 1, !*ok)
	}
	return nil
}

func readLink(ctx context.Context, tx *sql.Tx, w Window) ([]LinkCounters, error) {
	rows, err := tx.QueryContext(ctx, `SELECT check_name,sum(samples),sum(first_failed),sum(retried),sum(recovered),sum(retries)
 FROM monitor_health_link_hourly WHERE hour_ts_ms >= ? AND hour_ts_ms < ?
 GROUP BY check_name ORDER BY check_name`, w.StartMS, w.EndMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []LinkCounters{}
	for rows.Next() {
		var c LinkCounters
		if err := rows.Scan(&c.Check, &c.Samples, &c.FirstFailed, &c.Retried, &c.Recovered, &c.Retries); err != nil {
			return nil, err
		}
		result = append(result, c)
	}
	return result, rows.Err()
}

func writeLinkDigest(b *strings.Builder, rows []LinkCounters) {
	for _, c := range rows {
		label := "HTTPS"
		switch c.Check {
		case "report":
			fmt.Fprintf(b, "\n东京上报未确认 %d/%d", c.FirstFailed, c.Samples)
			continue
		case "https":
		default:
			label = "STUN " + strings.TrimPrefix(c.Check, "stun_")
		}
		fmt.Fprintf(b, "\n东京 %s 首试失败 %.1f%%（%d/%d）", label, float64(c.FirstFailed)*100/float64(c.Samples), c.FirstFailed, c.Samples)
		if c.Retried > 0 {
			fmt.Fprintf(b, " · 重试成功 %.1f%%（%d/%d）", float64(c.Recovered)*100/float64(c.Retried), c.Recovered, c.Retried)
		}
	}
}
