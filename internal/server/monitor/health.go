package monitor

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"regexp"
	"slices"
	"time"
)

type Probe string

const (
	HostProbe     Probe = "host"
	ExternalProbe Probe = "external"
	minuteMS      int64 = 60_000
)

type checkDefinition struct{ name, label string }

var probeChecks = map[Probe][]checkDefinition{
	HostProbe: {
		{"container", "容器"}, {"server", "Server 进程"}, {"apache", "Apache 转发"},
		{"stun_local", "本机 STUN"}, {"stun_third_party", "第三方 STUN"},
		{"cert_file", "证书文件"}, {"cert_renewal", "证书续期"}, {"disk", "磁盘"}, {"memory", "内存"},
	},
	ExternalProbe: {{"https", "外部 HTTPS"}, {"cert_external", "外部证书"}, {"stun_public", "公网 STUN"},
		{"stun_3478", "公网 STUN 3478"}, {"stun_3479", "公网 STUN 3479"}, {"stun_3480", "公网 STUN 3480"},
		{"link", "东京跨境线路"}},
}

var (
	ErrHealthBatch = errors.New("invalid health batch")
	ErrHealthTime  = errors.New("health samples are out of order or outside the reporting window")
	imageTag       = regexp.MustCompile(`^[A-Za-z0-9._:/@+-]{1,128}$`)
)

type healthBatch struct {
	live        bool
	commitCount int
	samples     []healthSample
}

type healthSample struct {
	collectedAt      int64
	image            string
	checks           map[string]healthCheck
	previousReportOK *bool
}

// Optional measurements distinguish zero from omission. Explicit null is not
// a measurement, image tag or reason code.
type probeField[T any] struct{ ptr *T }

func (f *probeField[T]) UnmarshalJSON(data []byte) error {
	if err := jsonv2.Unmarshal(data, &f.ptr); err != nil || f.ptr == nil {
		return ErrHealthBatch
	}
	return nil
}

type healthCheck struct {
	Name       string            `json:"name"`
	Status     string            `json:"status"`
	Attempts   probeField[int]   `json:"attempts"`
	DurationMS probeField[int64] `json:"durationMs"`
	// Probes supply restart counts, remaining certificate days, disk used %,
	// memory available % or the number of failed STUN endpoints.
	Value       probeField[float64] `json:"value"`
	Reason      probeField[string]  `json:"reason"`
	statusStart int64
}

func (c healthCheck) valid() bool {
	if n := c.Attempts.ptr; n != nil {
		limit := attemptLimit(c.Name)
		if *n < 1 || *n > limit {
			return false
		}
		if limit == 5 && (c.Status == "warn" || (c.Status == "fail" && *n != limit)) {
			return false
		}
		if c.Status == "warn" && (c.Reason.ptr == nil || (*c.Reason.ptr != "slow" && *c.Reason.ptr != "retry_ok")) {
			return false
		}
	}
	if d := c.DurationMS.ptr; d != nil && (*d < 0 || *d > 60_000) {
		return false
	}
	// JSON number decoding rejects non-finite and overflowing float64 values.
	reason := c.Reason.ptr
	switch c.Status {
	case "ok":
		return reason == nil
	case "warn", "fail":
		return reason != nil && *reason != "" && shortCode.MatchString(*reason)
	default:
		return false
	}
}

func minuteOf(ms int64) int64 { return ms / minuteMS * minuteMS }

func parseHealthBatch(probe Probe, body []byte, now int64) (healthBatch, error) {
	var wire struct {
		Live        *bool            `json:"live"`
		CommitCount int              `json:"commitCount"`
		Samples     []jsontext.Value `json:"samples"`
	}
	if jsonv2.Unmarshal(body, &wire, jsonv2.RejectUnknownMembers(true)) != nil || wire.Live == nil {
		return healthBatch{}, ErrHealthBatch
	}
	n := len(wire.Samples)
	if n < 1 || n > 5 || (wire.CommitCount != n && !(*wire.Live && n == 5 && wire.CommitCount == 4)) {
		return healthBatch{}, ErrHealthBatch
	}
	batch := healthBatch{live: *wire.Live, commitCount: wire.CommitCount}
	var previous int64 = -1
	for i, raw := range wire.Samples {
		sample, err := parseHealthSample(probe, raw)
		if err != nil {
			return healthBatch{}, err
		}
		minute := minuteOf(sample.collectedAt)
		if minute <= previous || sample.collectedAt > now+2*minuteMS ||
			(i < batch.commitCount && sample.collectedAt < now-(24*time.Hour+10*time.Minute).Milliseconds()) {
			return healthBatch{}, ErrHealthTime
		}
		previous = minute
		batch.samples = append(batch.samples, sample)
	}
	return batch, nil
}

func parseHealthSample(probe Probe, raw []byte) (healthSample, error) {
	var compact bytes.Buffer
	var wire struct {
		CollectedAt      *int64             `json:"collectedAt"`
		Image            probeField[string] `json:"image"`
		PreviousReportOK probeField[bool]   `json:"previousReportOK"`
		Checks           []healthCheck      `json:"checks"`
	}
	if json.Compact(&compact, raw) != nil || compact.Len() > 3072 ||
		jsonv2.Unmarshal(raw, &wire, jsonv2.RejectUnknownMembers(true)) != nil ||
		wire.CollectedAt == nil || *wire.CollectedAt < 0 || wire.Checks == nil {
		return healthSample{}, ErrHealthBatch
	}
	sample := healthSample{collectedAt: *wire.CollectedAt, checks: make(map[string]healthCheck)}
	if image := wire.Image.ptr; image != nil {
		if probe != HostProbe || !imageTag.MatchString(*image) {
			return healthSample{}, ErrHealthBatch
		}
		sample.image = *image
	}
	for _, check := range wire.Checks {
		known := slices.ContainsFunc(probeChecks[probe], func(d checkDefinition) bool { return d.name == check.Name })
		if _, exists := sample.checks[check.Name]; exists || !known || check.Name == "link" || !check.valid() {
			return healthSample{}, ErrHealthBatch
		}
		sample.checks[check.Name] = check
	}
	sample.previousReportOK = wire.PreviousReportOK.ptr
	if probe == ExternalProbe {
		if err := sample.classifyLink(); err != nil {
			return healthSample{}, err
		}
	} else if sample.previousReportOK != nil {
		return healthSample{}, ErrHealthBatch
	}
	return sample, nil
}

type streak struct {
	count int
	start int64
}

func (s *streak) observe(matches bool, at int64) {
	if !matches {
		*s = streak{}
		return
	}
	if s.count == 0 {
		s.start = at
	}
	s.count++
}

type checkState struct {
	nonOK, fail, ok   streak
	statusStart       int64
	incidentID, start int64
	level             string
	failNotified      bool
	warnDay           string
}

// History and live use independent instances of the same transition. Missing
// evidence breaks streaks, but only two confirmed successes end an incident.
func (s checkState) advance(probe Probe, status string, at int64, consecutive bool) checkState {
	if !consecutive || status == "" {
		s.nonOK, s.fail, s.ok = streak{}, streak{}, streak{}
		s.statusStart = 0
		if status == "" {
			return s
		}
	}
	if (status == "ok" && s.ok.count == 0) || (status == "fail" && s.fail.count == 0) ||
		(status == "warn" && (s.nonOK.count == 0 || s.fail.count > 0)) {
		s.statusStart = at
	}
	s.nonOK.observe(status != "ok", at)
	s.fail.observe(status == "fail", at)
	s.ok.observe(status == "ok", at)
	threshold := 2
	if probe == ExternalProbe {
		threshold = 3
	}
	switch {
	case s.level != "" && s.ok.count >= 2:
		s.level, s.start, s.incidentID, s.failNotified = "", 0, 0, false
	case s.fail.count >= threshold:
		if s.level == "" {
			s.start = s.fail.start
		}
		s.level = "fail"
	case s.level == "" && s.nonOK.count >= threshold:
		s.level, s.start = "warn", s.nonOK.start
	}
	return s
}

type healthRequest struct {
	ctx   context.Context
	probe Probe
	body  []byte
	done  chan healthResult
}

type healthResult struct {
	accepted int64
	err      error
}

// IngestHealth joins the recorder's single writer. An acknowledgement always
// refers to committed minutes, even when the sender retries a whole batch.
func (r *Recorder) IngestHealth(ctx context.Context, probe Probe, body []byte) (int64, error) {
	request := healthRequest{ctx, probe, body, make(chan healthResult, 1)}
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-r.done:
		return 0, sql.ErrConnDone
	case r.healthRequests <- request:
	}
	result := <-request.done
	return result.accepted, result.err
}

func (r *Recorder) writeHealth(ctx context.Context, probe Probe, body []byte, now int64) (int64, error) {
	batch, err := parseHealthBatch(probe, body, now)
	if err != nil {
		return 0, err
	}
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	p, err := readProgress(tx, probe)
	if err != nil {
		return 0, err
	}
	previous := p.acceptedThrough
	if err := commitHistory(tx, probe, &p, batch.samples[:batch.commitCount]); err != nil {
		return 0, err
	}
	last := batch.samples[len(batch.samples)-1]
	live := batch.live && p.fresh(last.collectedAt, now)
	if !live && p.acceptedThrough == previous {
		return previous, tx.Commit()
	}
	var alerts []notification
	if live {
		alerts, err = r.updateLive(tx, probe, &p, last, now)
		if err != nil {
			return 0, err
		}
	}
	if _, err = tx.Exec(`UPDATE monitor_health_probes SET accepted_ms=?, live_minute_ms=?,
live_received_ms=?, stale_notified=? WHERE probe=?`, p.acceptedThrough, p.liveMinute, p.lastLiveAt, p.staleNotified, probe); err != nil {
		return 0, err
	}
	// Publish a fresh result together with its committed heartbeat. A reader
	// takes the same lock while establishing its SQLite snapshot.
	if live {
		r.latestMu.Lock()
		defer r.latestMu.Unlock()
	}
	if err := commitMonitorWrite(tx, now); err != nil {
		return 0, err
	}
	if live {
		r.latest[probe] = last
	}
	for _, alert := range alerts {
		r.alerts.send(alert)
	}
	return p.acceptedThrough, nil
}
