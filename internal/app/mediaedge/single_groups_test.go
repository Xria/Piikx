package mediaedge

import (
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/media/encoded"
	"github.com/livekit/livekit-server/pkg/sfu"
)

// One-to-one quality: a single original that a slower consumer can leave for
// one additional original-size encode, never more than two encoders in total.
func TestSingleOriginalGroupsIsolateSlowerConsumer(t *testing.T) {
	engine := &Engine{}
	source, err := engine.NewSource("vp8", 3, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if err = source.SetFormat(0, 1920, 1080); err != nil {
		t.Fatal(err)
	}
	if err = source.ConfigureOutputs([]uint32{20_000_000, 20_000_000, 20_000_000}); err == nil {
		t.Fatal("a single original accepted a third encoder")
	}
	if err = source.ConfigureOutputs([]uint32{20_000_000, 20_000_000}); err != nil {
		t.Fatal(err)
	}
	if err = source.SetFormat(1, 1920, 1080); err != nil {
		t.Fatal(err)
	}
	fast, slow := &groupTestConsumer{source.media.Source}, &groupTestConsumer{source.media.Source}
	demands := []outputDemand{
		{consumer: fast, budget: 20_000_000, active: true, lower: true},
		{consumer: slow, budget: 20_000_000, active: true, lower: true},
	}
	var tick time.Duration
	plan := func() OutputPlan {
		t.Helper()
		source.writeMu.Lock()
		defer source.writeMu.Unlock()
		tick += time.Second
		if err := source.beginGroupFrame(tick, time.Unix(0, 0).Add(tick)); err != nil {
			t.Fatal(err)
		}
		value, err := source.planGroups(demands)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	rate := func(budget uint32) uint32 {
		return uint32(max(1000, min(source.media.CodecBudget(0, int64(budget)), 20_000_000)))
	}

	shared := plan()
	if source.memberships[fast] != source.memberships[slow] || !shared.Active[0] || shared.Active[1] ||
		shared.Bitrates[0] != rate(20_000_000) {
		t.Fatalf("equal budgets did not share the original: %+v", shared)
	}

	// The consumer whose budget changed leaves; the incumbent keeps the original.
	demands[1].budget = 6_000_000
	plan()
	moved := source.memberships[slow]
	if moved == nil || moved.slot != 1 || source.memberships[fast] == nil || source.memberships[fast].slot != 0 {
		t.Fatal("a differing budget did not prepare the second encoder")
	}
	if slow.CurrentSource() != source.media.Source {
		t.Fatal("the consumer moved before its group produced a recovery frame")
	}
	// The group's recovery frame installs its member through the write path.
	frame := encoded.Frame{Data: sfu.VP8KeyFrame8x8, PTS: tick, Duration: time.Second / 60, Recovery: true}
	if err = source.WriteVideo(1, frame); err != nil {
		t.Fatal(err)
	}
	if slow.CurrentSource() != moved.media.Source || fast.CurrentSource() != source.media.Source {
		t.Fatal("the recovery frame did not install only the moved consumer")
	}
	split := plan()
	if !split.Active[0] || !split.Active[1] || split.Bitrates[0] != rate(20_000_000) || split.Bitrates[1] != rate(6_000_000) {
		t.Fatalf("each encoder did not follow its own consumer: %+v", split)
	}

	third := &groupTestConsumer{source.media.Source}
	demands = append(demands, outputDemand{consumer: third, budget: 3_000_000, active: true, lower: true})
	crowded := plan()
	if len(crowded.Active) != 2 || len(source.groups) != 2 || source.memberships[third] != nil {
		t.Fatal("a third budget created another encoder")
	}
	if crowded.Bitrates[0] != rate(20_000_000) || crowded.Bitrates[1] != rate(6_000_000) {
		t.Fatalf("an unplaced consumer changed an occupied encoder: %+v", crowded)
	}
	demands = demands[:2]

	demands[1].active = false
	retired := plan()
	if retired.Active[1] || !retired.Active[0] {
		t.Fatalf("the departed consumer kept its encoder: %+v", retired)
	}
}

func TestSingleOriginalWithoutGroupsWritesDirectly(t *testing.T) {
	engine := &Engine{}
	source, err := engine.NewSource("vp8", 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if err = source.SetFormat(0, 1920, 1080); err != nil {
		t.Fatal(err)
	}
	if err = source.ConfigureOutputs([]uint32{20_000_000}); err != nil {
		t.Fatal(err)
	}
	plan, err := source.beginFrame(time.Second, time.Unix(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Active) != 1 || source.groups != nil {
		t.Fatalf("an ungrouped original planned groups: %+v", plan)
	}
	frame := encoded.Frame{Data: sfu.VP8KeyFrame8x8, PTS: time.Second, Duration: time.Second / 60, Recovery: true}
	if err = source.WriteVideo(0, frame); err != nil {
		t.Fatal(err)
	}
}
