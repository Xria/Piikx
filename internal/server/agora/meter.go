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

// coefficient prices one subscription to a single video stream of pixels
// (0 when the publication has not reported its size yet: assume Full HD).
func coefficient(level Level, pixels int) float64 {
	table := realtimeCoefficients
	if level == LevelEconomy {
		table = economyCoefficients
	}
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

// charge accrues one participant until it leaves, plus leaveTail.
type charge struct {
	rate      func() float64
	accrued   time.Time
	leftUntil time.Time // zero while the participant is active
}

// meter only over-counts: every participant accrues from credential issue,
// the Host bills as audio, and unknown sizes bill as Full HD.
type meter struct {
	path       string
	budget     float64 // standard seconds
	month      string
	used       float64
	exhausted  bool
	persisted  time.Time
	charges    map[*charge]struct{}
	loadFailed error
}

func newMeter(path string, minutes int, now time.Time) *meter {
	m := &meter{path: path, budget: float64(minutes) * 60, month: monthOf(now), charges: map[*charge]struct{}{}, persisted: now}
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

func (m *meter) start(rate func() float64, now time.Time) *charge {
	entry := &charge{rate: rate, accrued: now}
	m.charges[entry] = struct{}{}
	return entry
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
		until := now
		if !entry.leftUntil.IsZero() && entry.leftUntil.Before(now) {
			until = entry.leftUntil
		}
		if until.After(entry.accrued) {
			m.used += until.Sub(entry.accrued).Seconds() * entry.rate()
			entry.accrued = until
		}
		if !entry.leftUntil.IsZero() && !entry.accrued.Before(entry.leftUntil) {
			delete(m.charges, entry)
		}
	}
	if m.exhausted || m.used < m.budget {
		return false
	}
	m.exhausted = true
	return true
}

// save writes the month atomically. A failed write leaves the previous record.
func (m *meter) save(now time.Time) error {
	if m.loadFailed != nil {
		m.persisted = now
		return nil
	}
	data, err := json.Marshal(usageFile{Month: m.month, StandardSeconds: m.used})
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
