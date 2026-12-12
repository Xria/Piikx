package agora

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// beijing is Agora's settlement calendar: usage resets on the 1st, UTC+8.
var beijing = time.FixedZone("UTC+8", 8*60*60)

// leaveTail charges a participant for a short time after Piik retires it,
// covering a client that has not yet left the channel.
const leaveTail = time.Minute

// Standard-minute coefficients for audio, HD, Full HD, 2K and 2K+ from the
// Shengwang billing rules. Level 1 audiences bill as 极速直播 viewers.
var (
	realtimeCoefficients = [5]float64{1, 4, 9, 16, 36}
	economyCoefficients  = [5]float64{0.57, 2, 4.57, 8, 18}
)

// pausedPictureRelease is how long a share stays paused before its Host
// withdraws the Agora picture (AGORA_PAUSE_UNPUBLISH_MS in the client).
const pausedPictureRelease = 3 * time.Minute

func coefficients(level Level) [5]float64 {
	if level == LevelEconomy {
		return economyCoefficients
	}
	return realtimeCoefficients
}

// audioCoefficient prices a Viewer whose Host has withdrawn the picture. It is
// an upper bound: the Host also withdraws share audio.
func audioCoefficient(level Level) float64 {
	return coefficients(level)[0]
}

// coefficient prices one subscription to a single video stream of pixels
// (0 when the publication has not reported its size yet: assume Full HD).
func coefficient(level Level, pixels int) float64 {
	table := coefficients(level)
	switch {
	case pixels == 0:
		return table[2]
	case pixels <= 921_600:
		return table[1]
	case pixels <= 2_073_600:
		return table[2]
	case pixels <= 3_686_400:
		return table[3]
	}
	return table[4]
}

// usageFile is the persisted month. It holds no media-path identifiers.
type usageFile struct {
	Month           string  `json:"month"`
	StandardSeconds float64 `json:"standardSeconds"`
}

// charge accrues one participant until it leaves, plus leaveTail. Agora
// removes a participant whose token expires, so a charge also ends leaveTail
// after its latest token expires, even if Piik misses the departure. share
// names the share generation that issued the credentials, so the Host can see
// what one broadcast cost.
type charge struct {
	// rate prices an interval from the state at its start. A rate that drops
	// later in the interval is still charged at the higher start rate.
	rate      func(time.Time) float64
	share     string
	accrued   time.Time
	expires   time.Time // latest issued token's expiry
	leftUntil time.Time // zero while the participant is active
	spent     float64   // standard seconds charged so far
}

// end is when the charge stops accruing.
func (entry *charge) end() time.Time {
	end := entry.expires.Add(leaveTail)
	if !entry.leftUntil.IsZero() && entry.leftUntil.Before(end) {
		end = entry.leftUntil
	}
	return end
}

// The meter estimates conservatively from the last monthly correction:
// charges start at credential issue, Hosts bill as audio, unknown sizes as Full HD.
type meter struct {
	path       string
	budget     float64 // standard seconds
	month      string
	used       float64
	exhausted  bool
	persisted  time.Time
	charges    map[*charge]struct{}
	shareSpent map[string]float64 // completed shares this month
	loadFailed error
}

// Snapshot is the metered state one Host may display.
type Snapshot struct {
	Month         string
	UsedSeconds   float64
	BudgetSeconds float64
	ShareSeconds  float64
	Exhausted     bool
	Unavailable   bool
}

func newMeter(path string, minutes int, now time.Time) *meter {
	m := &meter{path: path, budget: float64(minutes) * 60, month: monthOf(now),
		charges: map[*charge]struct{}{}, shareSpent: map[string]float64{}, persisted: now}
	data, err := os.ReadFile(path)
	var stored struct {
		Month           string   `json:"month"`
		StandardSeconds *float64 `json:"standardSeconds"`
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		m.loadFailed = err
	case json.Unmarshal(data, &stored) != nil || !validMonth(stored.Month) || stored.StandardSeconds == nil || *stored.StandardSeconds < 0:
		m.loadFailed = errors.New("Agora usage file is malformed")
	case stored.Month == m.month:
		m.used = *stored.StandardSeconds
	}
	if m.loadFailed != nil {
		// An unreadable record cannot prove remaining budget.
		m.used = m.budget
	}
	m.exhausted = m.used >= m.budget
	return m
}

func monthOf(now time.Time) string {
	return now.In(beijing).Format("2006-01")
}

func validMonth(month string) bool {
	_, err := time.Parse("2006-01", month)
	return err == nil
}

func (m *meter) start(share string, rate func(time.Time) float64, now time.Time) *charge {
	entry := &charge{rate: rate, share: share, accrued: now, expires: now.Add(tokenLifetime)}
	m.charges[entry] = struct{}{}
	return entry
}

// renew extends a live participant's charge for a newly issued token. A charge
// that already expired resumes from now: its participant was out of Agora.
func (m *meter) renew(entry *charge, now time.Time) {
	if entry == nil || !entry.leftUntil.IsZero() {
		return
	}
	if _, live := m.charges[entry]; !live {
		entry.accrued = now
		// accrue already moved this charge's spent seconds into shareSpent;
		// the resumed charge starts a fresh share contribution.
		entry.spent = 0
		m.charges[entry] = struct{}{}
	}
	entry.expires = now.Add(tokenLifetime)
}

func (m *meter) stop(entry *charge, now time.Time) {
	if entry != nil && entry.leftUntil.IsZero() {
		entry.leftUntil = now.Add(leaveTail)
	}
}

// accrue reports whether this call spent the budget.
func (m *meter) accrue(now time.Time) bool {
	if month := monthOf(now); month != m.month {
		m.month, m.used, m.loadFailed = month, 0, nil
		m.shareSpent = map[string]float64{}
		m.exhausted = m.used >= m.budget
		local := now.In(beijing)
		start := time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, beijing)
		for entry := range m.charges {
			if entry.accrued.Before(start) {
				entry.accrued = start
			}
		}
	}
	for entry := range m.charges {
		end := entry.end()
		until := now
		if end.Before(until) {
			until = end
		}
		if until.After(entry.accrued) {
			delta := until.Sub(entry.accrued).Seconds() * entry.rate(entry.accrued)
			m.used += delta
			entry.spent += delta
			entry.accrued = until
		}
		if !entry.accrued.Before(end) {
			if entry.share != "" {
				m.shareSpent[entry.share] += entry.spent
			}
			delete(m.charges, entry)
		}
	}
	if m.exhausted || m.used < m.budget {
		return false
	}
	m.exhausted = true
	return true
}

// shareUsageLocked reports the standard seconds a share generation spent.
// Charges that already ended are kept in shareSpent so a Viewer leaving early
// does not lower the Host's total.
func (m *meter) shareUsageLocked(share string) float64 {
	if share == "" {
		return 0
	}
	total := m.shareSpent[share]
	for entry := range m.charges {
		if entry.share == share {
			total += entry.spent
		}
	}
	return total
}

// snapshotLocked reports the month and one share's usage. Callers accrue first.
func (m *meter) snapshotLocked(share string) Snapshot {
	return Snapshot{
		Month:         m.month,
		UsedSeconds:   m.used,
		BudgetSeconds: m.budget,
		ShareSeconds:  m.shareUsageLocked(share),
		Exhausted:     m.exhausted,
		Unavailable:   m.loadFailed != nil,
	}
}

// Settle live charges through the correction, keeping per-share usage intact.
// Publish the new monthly total only after the atomic replacement succeeds.
func (m *meter) correctRemaining(now time.Time, month string, minutes int) (spent bool, err error) {
	if month != monthOf(now) || minutes < 0 || float64(minutes) > m.budget/60 {
		return false, ErrInvalidQuota
	}
	wasExhausted := m.month == month && m.exhausted
	spent = m.accrue(now)
	if m.loadFailed != nil {
		return spent, m.loadFailed
	}
	used := m.budget - float64(minutes)*60
	if err := m.writeUsage(now, used); err != nil {
		return spent, err
	}
	m.used, m.exhausted = used, minutes == 0
	return !wasExhausted && m.exhausted, nil
}

// save writes the month atomically. A failed write leaves the previous record.
func (m *meter) save(now time.Time) error {
	if m.loadFailed != nil {
		m.persisted = now
		return nil
	}
	return m.writeUsage(now, m.used)
}

func (m *meter) writeUsage(now time.Time, used float64) error {
	data, err := json.Marshal(usageFile{Month: m.month, StandardSeconds: used})
	if err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(m.path), ".agora-usage-*.json")
	if err != nil {
		return err
	}
	name := temporary.Name()
	_, err = temporary.Write(data)
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(name, m.path)
	}
	if err != nil {
		_ = os.Remove(name)
		return err
	}
	m.persisted = now
	return nil
}
