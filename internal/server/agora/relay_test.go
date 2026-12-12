package agora

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/media/forwarding"
	"github.com/TNTcraftHIM/Piik/internal/server/sfu"
	"github.com/pion/webrtc/v4"
)

var testPublication = sfu.ResourceFence{RoomID: "test-room", ShareGeneration: "test-share", PublicationGeneration: "test-publication"}

func viewerFence(id string) sfu.SubscriptionFence {
	return sfu.SubscriptionFence{ResourceFence: testPublication, ViewerPeerID: id, ConnectionID: "edge-" + id}
}

type relayTestMedia struct {
	Media
	prepared int
}

func (relayTestMedia) CloseSubscription(sfu.SubscriptionFence, string) error { return nil }
func (relayTestMedia) ClosePublication(sfu.ResourceFence) error              { return nil }
func (m *relayTestMedia) PreparePublication(sfu.ResourceFence, string, sfu.PublicationMedia) error {
	m.prepared++
	return nil
}

func testRelay(t *testing.T, minutes int, exhausted func()) (*Relay, func(time.Duration)) {
	t.Helper()
	var clock atomic.Int64
	clock.Store(time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC).UnixNano())
	relay := New(&relayTestMedia{}, Options{
		AppID: strings.Repeat("A", 32), Certificate: strings.Repeat("b", 32), MonthlyMinutes: minutes,
		UsagePath: filepath.Join(t.TempDir(), "usage.json"), Exhausted: exhausted,
		Now: func() time.Time { return time.Unix(0, clock.Load()) },
	})
	t.Cleanup(func() {
		if err := relay.Close(); err != nil {
			t.Error(err)
		}
	})
	return relay, func(elapsed time.Duration) { clock.Add(int64(elapsed)) }
}

func checkUsage(t *testing.T, relay *Relay, seconds float64, count int) {
	t.Helper()
	_ = relay.Exhausted()
	relay.mu.Lock()
	defer relay.mu.Unlock()
	if math.Abs(relay.meter.used-seconds) > 1e-6 || len(relay.meter.charges) != count {
		t.Fatalf("got %.4f standard seconds and %d charges, want %.4f and %d", relay.meter.used, len(relay.meter.charges), seconds, count)
	}
}

func TestAgoraVideoCoefficientsAccrueAtPreviousRate(t *testing.T) {
	for _, tt := range []struct {
		name  string
		rate  [5]float64
		level Level
	}{
		{"economy", [5]float64{4.57, 2, 4.57, 8, 18}, LevelEconomy},
		{"realtime", [5]float64{9, 4, 9, 16, 36}, LevelRealtime},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for i, pixels := range []int{0, 1280 * 720, 1920 * 1080, 2560 * 1440, 2561 * 1440} {
				if got := coefficient(tt.level, pixels); got != tt.rate[i] {
					t.Fatalf("coefficient(%v, %d) = %.2f, want %.2f", tt.level, pixels, got, tt.rate[i])
				}
			}
			relay, advance := testRelay(t, 100, nil)
			if _, err := relay.Host(testPublication, "host", tt.level); err != nil {
				t.Fatal(err)
			}
			if _, err := relay.Viewer(viewerFence("a"), "video-a"); err != nil {
				t.Fatal(err)
			}
			used := 0.0
			for i, size := range [][2]uint32{{0, 0}, {1280, 720}, {1920, 1080}} {
				media := sfu.PublicationMedia{Formats: []forwarding.LayerFormat{{Width: size[0], Height: size[1]}}}
				if err := relay.UpdatePublication(testPublication, "host", media); err != nil {
					t.Fatal(err)
				}
				checkUsage(t, relay, used, 2)
				advance(10 * time.Second)
				used += 10 * (1 + tt.rate[i]) // Host is always billed at 1x.
			}
			checkUsage(t, relay, used, 2)
		})
	}
}

func TestAgoraUsageReportsShareAndMonth(t *testing.T) {
	relay, advance := testRelay(t, 100, nil)
	usage := relay.Usage("")
	if usage.Month != "2026-12" || usage.BudgetSeconds != 6000 || usage.UsedSeconds != 0 ||
		usage.ShareSeconds != 0 || usage.Exhausted || usage.Unavailable {
		t.Fatalf("fresh usage = %+v", usage)
	}
	if _, err := relay.Host(testPublication, "host", LevelEconomy); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.Viewer(viewerFence("a"), "video-a"); err != nil {
		t.Fatal(err)
	}
	advance(30 * time.Second)
	usage = relay.Usage(testPublication.ShareGeneration)
	// Host at 1 plus one Full HD economy Viewer at 4.57.
	if math.Abs(usage.ShareSeconds-30*(1+4.57)) > 1e-6 || math.Abs(usage.UsedSeconds-usage.ShareSeconds) > 1e-6 {
		t.Fatalf("share usage = %+v", usage)
	}
	if other := relay.Usage("another-share"); other.ShareSeconds != 0 {
		t.Fatalf("another share reported usage: %+v", other)
	}
	// A retired Viewer keeps its 60-second tail in the share total while the
	// Host keeps billing until the publication ends.
	relay.RetireSubscription(viewerFence("a"), "video-a")
	advance(61 * time.Second)
	want := 30*(1+4.57) + 60*4.57 + 61
	usage = relay.Usage(testPublication.ShareGeneration)
	if math.Abs(usage.ShareSeconds-want) > 1e-6 {
		t.Fatalf("share usage after retirement = %+v, want %.2f", usage, want)
	}
	// Ending the publication must not erase what the share already spent.
	relay.DetachPublication(testPublication)
	advance(61 * time.Second)
	want += 60
	usage = relay.Usage(testPublication.ShareGeneration)
	if math.Abs(usage.ShareSeconds-want) > 1e-6 {
		t.Fatalf("share usage after detach = %+v, want %.2f", usage, want)
	}
	// The next Beijing month starts with no share usage.
	advance(31 * 24 * time.Hour)
	if usage = relay.Usage(testPublication.ShareGeneration); usage.Month == "2026-12" || usage.ShareSeconds != 0 || usage.UsedSeconds != 0 {
		t.Fatalf("usage after the month rollover = %+v", usage)
	}
}

func TestCorrectRemainingSettlesLiveChargesAndPersistsOnlyTheMonth(t *testing.T) {
	relay, advance := testRelay(t, 100, nil)
	if _, err := relay.Host(testPublication, "host", LevelEconomy); err != nil {
		t.Fatal(err)
	}
	advance(90 * time.Second)
	usage, err := relay.CorrectRemaining("2026-12", 80)
	if err != nil || usage.UsedSeconds != 1200 || usage.Exhausted || usage.BudgetSeconds != 6000 {
		t.Fatalf("correction = %+v, %v", usage, err)
	}
	if restored := newMeter(relay.options.UsagePath, 100, relay.options.Now()); restored.used != 1200 {
		t.Fatalf("restored usage = %v", restored.used)
	}
	advance(20 * time.Second)
	if got := relay.Usage(testPublication.ShareGeneration); got.UsedSeconds != 1220 || got.ShareSeconds != 110 {
		t.Fatalf("usage after correction = %+v", got)
	}
	advance(31 * 24 * time.Hour)
	if _, err := relay.CorrectRemaining("2026-12", 0); !errors.Is(err, ErrInvalidQuota) {
		t.Fatalf("stale correction = %v", err)
	}
	if got := relay.Usage(""); got.Month != "2027-01" || got.UsedSeconds != 0 || got.Exhausted {
		t.Fatalf("usage in new month = %+v", got)
	}
}

func TestCorrectRemainingAppliesQuotaAndRestoresAdmission(t *testing.T) {
	exhausted := make(chan struct{}, 1)
	relay, _ := testRelay(t, 100, func() { exhausted <- struct{}{} })
	var observed atomic.Pointer[Snapshot]
	relay.SetUsageObserver(func(usage Snapshot, _ time.Time) { observed.Store(&usage) })
	usage, err := relay.CorrectRemaining("2026-12", 0)
	if err != nil || !usage.Exhausted || usage.UsedSeconds != 6000 || observed.Load() == nil || *observed.Load() != usage {
		t.Fatalf("exhaustion = %+v, %v", usage, err)
	}
	select {
	case <-exhausted:
	case <-time.After(2 * time.Second):
		t.Fatal("did not notify signaling")
	}
	if _, err := relay.Host(testPublication, "host", LevelEconomy); !errors.Is(err, ErrExhausted) {
		t.Fatalf("admission at zero = %v", err)
	}
	usage, err = relay.CorrectRemaining("2026-12", 100)
	if err != nil || usage.Exhausted || usage.UsedSeconds != 0 || *observed.Load() != usage {
		t.Fatalf("restored quota = %+v, %v", usage, err)
	}
	if _, err := relay.Host(testPublication, "host", LevelEconomy); err != nil {
		t.Fatal(err)
	}
}

func TestCorrectRemainingDoesNotPublishFailedWrites(t *testing.T) {
	relay, _ := testRelay(t, 100, nil)
	path := relay.options.UsagePath
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.CorrectRemaining("2026-12", 0); err == nil {
		t.Fatal("correction succeeded with unwritable destination")
	}
	if got := relay.Usage(""); got.UsedSeconds != 0 || got.Exhausted {
		t.Fatalf("failed correction changed usage: %+v", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

func TestAgoraShareUsageSurvivesAChargeResume(t *testing.T) {
	relay, advance := testRelay(t, 100, nil)
	if _, err := relay.Host(testPublication, "host", LevelEconomy); err != nil {
		t.Fatal(err)
	}
	// The token and its leave tail end before a renewal arrives.
	advance(11 * time.Minute)
	if usage := relay.Usage(testPublication.ShareGeneration); math.Abs(usage.ShareSeconds-660) > 1e-6 {
		t.Fatalf("expired charge = %+v, want 660 seconds", usage)
	}
	advance(time.Minute)
	if _, err := relay.Host(testPublication, "host", LevelEconomy); err != nil {
		t.Fatal(err)
	}
	advance(time.Minute)
	// 11 expired minutes plus the resumed minute; the earlier total must not
	// be counted twice when the charge is added to shareSpent again.
	if usage := relay.Usage(testPublication.ShareGeneration); math.Abs(usage.ShareSeconds-720) > 1e-6 {
		t.Fatalf("resumed share usage = %+v, want 720 seconds", usage)
	}
}

func TestAgoraPicturePixelCeiling(t *testing.T) {
	inner := &relayTestMedia{}
	var clock atomic.Int64
	clock.Store(time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC).UnixNano())
	relay := New(inner, Options{
		AppID: strings.Repeat("A", 32), Certificate: strings.Repeat("b", 32), MonthlyMinutes: 100,
		UsagePath: filepath.Join(t.TempDir(), "usage.json"),
		Now:       func() time.Time { return time.Unix(0, clock.Load()) },
	})
	t.Cleanup(func() { _ = relay.Close() })

	// Non-Agora publications delegate to the embedded runtime without Agora's 1080p ceiling.
	oversized := sfu.PublicationMedia{Formats: []forwarding.LayerFormat{{Width: 2560, Height: 1440}}}
	if err := relay.PreparePublication(testPublication, "embedded-host", oversized); err != nil || inner.prepared != 1 {
		t.Fatalf("non-Agora publication was blocked: err=%v prepared=%d", err, inner.prepared)
	}

	if _, err := relay.Host(testPublication, "host", LevelRealtime); err != nil {
		t.Fatal(err)
	}
	for _, size := range [][2]uint32{{1921, 1080}, {2560, 1440}} {
		media := sfu.PublicationMedia{Formats: []forwarding.LayerFormat{{Width: size[0], Height: size[1]}}}
		if err := relay.PreparePublication(testPublication, "host", media); !errors.Is(err, ErrPictureTooLarge) {
			t.Fatalf("PreparePublication(%dx%d) err = %v, want ErrPictureTooLarge", size[0], size[1], err)
		}
		if relay.HasPublication(testPublication, "host") {
			t.Fatal("oversized PreparePublication marked facet ready")
		}
	}
	for _, size := range [][2]uint32{{1920, 1080}, {1080, 1920}} {
		media := sfu.PublicationMedia{Formats: []forwarding.LayerFormat{{Width: size[0], Height: size[1]}}}
		if err := relay.PreparePublication(testPublication, "host", media); err != nil {
			t.Fatalf("PreparePublication(%dx%d) failed: %v", size[0], size[1], err)
		}
	}
	if !relay.HasPublication(testPublication, "host") {
		t.Fatal("1080p PreparePublication did not mark facet ready")
	}
	if err := relay.UpdatePublication(testPublication, "host", oversized); !errors.Is(err, ErrPictureTooLarge) {
		t.Fatalf("UpdatePublication(2560x1440) err = %v, want ErrPictureTooLarge", err)
	}
	relay.mu.Lock()
	gotPixels := relay.facets[facetKey{fence: testPublication, connectionID: "host"}].pixels
	relay.mu.Unlock()
	if gotPixels != maxPicturePixels {
		t.Fatalf("oversized UpdatePublication mutated pixels to %d, want %d", gotPixels, maxPicturePixels)
	}
}

func TestAgoraRetirementKeepsSixtySecondTail(t *testing.T) {
	for _, mode := range []string{"subscription", "publication", "picture"} {
		t.Run(mode, func(t *testing.T) {
			relay, advance := testRelay(t, 100, nil)
			fence := viewerFence("a")
			if _, err := relay.Host(testPublication, "host", LevelRealtime); err != nil {
				t.Fatal(err)
			}
			if _, err := relay.Viewer(fence, "video-a"); err != nil {
				t.Fatal(err)
			}
			advance(10 * time.Second)
			var err error
			switch mode {
			case "subscription":
				err = relay.CloseSubscription(fence, fence.ConnectionID)
			case "publication":
				err = relay.ClosePublication(testPublication)
			case "picture":
				if closePhysical := relay.RetirePublication(testPublication, "host"); closePhysical != nil {
					t.Fatal("Agora picture retirement required physical cleanup")
				}
			}
			if err != nil || relay.Subscribed(fence, "video-a") || relay.Carries(testPublication, "host") != (mode == "subscription") {
				t.Fatal("retirement left incorrect live connections")
			}
			advance(59 * time.Second)
			checkUsage(t, relay, 690, 2)
			advance(time.Second)
			if mode == "subscription" {
				checkUsage(t, relay, 700, 1)
				advance(time.Minute)
				checkUsage(t, relay, 760, 1)
			} else {
				checkUsage(t, relay, 700, 0)
				advance(time.Minute)
				checkUsage(t, relay, 700, 0)
			}
		})
	}
}

// A missed retirement cannot charge past what Agora allows: a participant is
// removed when its token expires, so its charge ends a tail after that expiry.
func TestAgoraChargeEndsAfterTokenExpiry(t *testing.T) {
	relay, advance := testRelay(t, 1000, nil)
	fence := viewerFence("a")
	if _, err := relay.Host(testPublication, "host", LevelRealtime); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.Viewer(fence, "video-a"); err != nil {
		t.Fatal(err)
	}
	advance(tokenLifetime)
	checkUsage(t, relay, 600*(1+9), 2)
	if config, err := relay.RenewHost(testPublication, "host"); err != nil || config == nil {
		t.Fatalf("host renewal = %v, %v", config, err)
	}
	advance(2 * time.Minute)
	// The viewer's charge stopped one tail after its unrenewed token expired.
	checkUsage(t, relay, 6000+60*9+120, 1)
	if config, err := relay.RenewViewer(fence, "video-a"); err != nil || config == nil {
		t.Fatalf("viewer renewal = %v, %v", config, err)
	}
	advance(time.Minute)
	// A late renewal resumes from its issue time, not from the expired gap.
	checkUsage(t, relay, 6660+60*(1+9), 2)
}

// A share paused past the Host's picture withdrawal bills Viewers as audio.
func TestAgoraPausedShareBillsViewersAsAudio(t *testing.T) {
	relay, advance := testRelay(t, 1000, nil)
	if _, err := relay.Host(testPublication, "host", LevelEconomy); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.Viewer(viewerFence("a"), "video-a"); err != nil {
		t.Fatal(err)
	}
	relay.SetRoomPaused(testPublication.RoomID, true)
	advance(2 * time.Minute)
	relay.SetRoomPaused(testPublication.RoomID, true) // keeps the original pause time
	advance(time.Minute)
	checkUsage(t, relay, 180*(1+4.57), 2)
	advance(time.Minute)
	checkUsage(t, relay, 180*(1+4.57)+60*(1+0.57), 2)
	relay.SetRoomPaused(testPublication.RoomID, false)
	advance(time.Minute)
	checkUsage(t, relay, 180*(1+4.57)+60*(1+0.57)+60*(1+4.57), 2)
}

func TestAgoraMeterPersistenceAndBeijingMidnight(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	now := time.Date(2026, 12, 31, 15, 59, 0, 0, time.UTC)
	m := newMeter(path, 1, now)
	m.start("share", func(time.Time) float64 { return 2 }, now)
	if !m.accrue(now.Add(31*time.Second)) || m.save(now) != nil || !newMeter(path, 1, now).exhausted {
		t.Fatal("meter did not persist exhaustion across restart")
	}
	next := now.Add(61 * time.Second)
	m.accrue(next)
	if m.exhausted || m.month != "2027-01" || m.used != 2 {
		t.Fatal("meter did not count only the new Beijing month's usage")
	}
	if err := m.save(next); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	data, readErr := os.ReadFile(path)
	var stored map[string]any
	if err != nil || len(entries) != 1 || readErr != nil || json.Unmarshal(data, &stored) != nil ||
		len(stored) != 2 || stored["month"] != "2027-01" || stored["standardSeconds"] != float64(2) {
		t.Fatal("atomic save did not leave exactly the expected usage record")
	}
	if !newMeter(path, 0, next).exhausted {
		t.Fatal("zero budget should start exhausted")
	}
}

func TestAgoraMeterPreservesUnreadableUsageUntilRollover(t *testing.T) {
	now := time.Date(2026, 12, 31, 15, 59, 0, 0, time.UTC)
	for _, tt := range []struct{ name, contents string }{
		{"malformed", `{broken`}, {"missing usage", `{"month":"2026-12"}`}, {"unreadable", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.json")
			var err error
			if tt.name == "unreadable" {
				err = os.Mkdir(path, 0700)
			} else {
				err = os.WriteFile(path, []byte(tt.contents), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			m := newMeter(path, 1, now)
			if m.loadFailed == nil || !m.exhausted || m.save(now) != nil {
				t.Fatal("unreadable usage must lock out issuance and skip saving")
			}
			if _, err := m.correctRemaining(now, m.month, 1); err == nil || !m.exhausted {
				t.Fatal("correction overwrote unreadable usage")
			}
			if tt.name == "unreadable" {
				if info, err := os.Stat(path); err != nil || !info.IsDir() {
					t.Fatal("save replaced the unreadable path")
				}
			} else if data, err := os.ReadFile(path); err != nil || string(data) != tt.contents {
				t.Fatal("save changed the corrupted usage record")
			}
			next := now.Add(time.Minute)
			m.accrue(next)
			if m.loadFailed != nil || m.exhausted || m.used != 0 {
				t.Fatal("rollover did not clear the load failure and exhaustion")
			}
			err = m.save(next)
			if (err != nil) != (tt.name == "unreadable") {
				t.Fatal("save after rollover did not attempt atomic replacement")
			}
			entries, _ := os.ReadDir(filepath.Dir(path))
			if len(entries) != 1 {
				t.Fatal("temporary usage file was not cleaned up")
			}
		})
	}
}

func TestAgoraRenewalAndWebRTCIsolation(t *testing.T) {
	relay, advance := testRelay(t, 100, nil)
	unknown := viewerFence("unknown")
	if cfg, err := relay.RenewHost(testPublication, "host"); cfg != nil || err != nil {
		t.Fatal("renewal created an unknown publisher")
	}
	if cfg, err := relay.RenewViewer(unknown, "unknown"); cfg != nil || err != nil {
		t.Fatal("renewal created an unknown subscriber")
	}
	checkUsage(t, relay, 0, 0)
	host, err := relay.Host(testPublication, "host", LevelRealtime)
	if err != nil || host == nil || host.UID == 0 || host.UID != host.PublisherUID || host.AppID != strings.Repeat("A", 32) || host.Codec != "h264" {
		t.Fatal("invalid initial Host config")
	}
	seen := map[int64]bool{int64(host.UID): true}
	for _, id := range []string{"a", "b", "c"} {
		fence := viewerFence(id)
		viewer, err := relay.Viewer(fence, "video-"+id)
		if err != nil || viewer == nil || viewer.UID == 0 || seen[int64(viewer.UID)] || viewer.PublisherUID != host.UID ||
			viewer.Channel != host.Channel || viewer.Encryption != host.Encryption || viewer.AudienceLevel != host.AudienceLevel {
			t.Fatal("invalid or colliding viewer config")
		}
		seen[int64(viewer.UID)] = true
	}
	if relay.HasPublication(testPublication, "host") {
		t.Fatal("issued publisher was ready before its media announcement")
	}
	if err := relay.PreparePublication(testPublication, "host", sfu.PublicationMedia{}); err != nil || !relay.HasPublication(testPublication, "host") {
		t.Fatal("media announcement did not ready the facet")
	}
	advance(time.Second)
	if cfg, err := relay.RenewHost(testPublication, "host"); err != nil || cfg == nil || cfg.UID != host.UID || cfg.Token == host.Token {
		t.Fatal("host renewal failed to renew the same connection")
	}
	fence := viewerFence("a")
	viewer, _ := relay.Viewer(fence, "video-a")
	advance(time.Second)
	if cfg, err := relay.RenewViewer(fence, "video-a"); err != nil || cfg == nil || cfg.UID != viewer.UID || cfg.Token == viewer.Token {
		t.Fatal("viewer renewal failed to renew the same connection")
	}
	checkUsage(t, relay, 56, 4)
	_, demandErr := relay.PublicationDemand(testPublication, "host")
	_, offerErr := relay.AcceptPublisherOffer(testPublication, "host", webrtc.SessionDescription{})
	_, restartErr := relay.RestartSubscriber(fence, "video-a")
	for _, err := range []error{demandErr, offerErr, restartErr,
		relay.AddPublisherICE(testPublication, "host", webrtc.ICECandidateInit{}),
		relay.ApplySubscriberAnswer(fence, "video-a", webrtc.SessionDescription{}),
		relay.AddSubscriberICE(fence, "video-a", webrtc.ICECandidateInit{})} {
		if !errors.Is(err, errNoWebRTC) {
			t.Fatal("Agora signaling reached embedded WebRTC")
		}
	}
	if desc, err := relay.PrepareSubscriber(t.Context(), fence, "video-a"); err != nil || desc.SDP != "" {
		t.Fatal("Agora subscriber requested an SDP offer")
	}
	if closePhysical := relay.RetirePublication(testPublication, "host"); closePhysical != nil {
		t.Fatal("Agora picture retirement required physical cleanup")
	}
	if cfg, err := relay.RenewHost(testPublication, "host"); cfg != nil || err != nil {
		t.Fatal("renewed a retired publisher")
	}
	if cfg, err := relay.RenewViewer(fence, "video-a"); cfg != nil || err != nil {
		t.Fatal("renewed a retired subscriber")
	}
	checkUsage(t, relay, 56, 4)
	advance(5 * time.Second)
	if err := relay.Close(); err != nil {
		t.Fatal(err)
	}
	if m := newMeter(relay.meter.path, 100, relay.options.Now()); m.used != 196 {
		t.Fatal("shutdown did not accrue and save the final interval")
	}
}

func TestAgoraExhaustionCallbackCanReenterRelay(t *testing.T) {
	called := make(chan bool, 1)
	var relay *Relay
	relay, advance := testRelay(t, 1, func() { called <- relay.Exhausted() })
	if _, err := relay.Host(testPublication, "host", LevelEconomy); err != nil {
		t.Fatal(err)
	}
	advance(time.Minute)
	if _, err := relay.RenewHost(testPublication, "host"); !errors.Is(err, ErrExhausted) {
		t.Fatal("renewal reused stale usage")
	}
	select {
	case exhausted := <-called:
		if !exhausted {
			t.Fatal("callback ran before the meter became exhausted")
		}
	case <-time.After(time.Second):
		t.Fatal("exhaustion callback could not reenter the relay")
	}
}
