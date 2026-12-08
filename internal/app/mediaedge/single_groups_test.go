package mediaedge

import (
	"slices"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/media/encoded"
	"github.com/livekit/livekit-server/pkg/sfu"
	"github.com/livekit/livekit-server/pkg/sfu/bwe"
	"github.com/pion/rtcp"
)

func TestCappedSingleOriginalSharesEncoderUntilCongestion(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	engine, err := NewEngine(EngineOptions{BindAddress: "127.0.0.1:0", IncludeLoopback: true, InitialBitrate: 20_000_000})
	check(err)
	defer engine.Close()
	source, err := engine.NewSource("vp8", 3, 1, nil)
	check(err)
	defer source.Close()
	check(source.ConfigureOutputs([]uint32{20_000_000, 20_000_000}))
	check(source.SetUploadLimit(16_000_000))
	cap := uint32(12_000_000)
	first, err := engine.NewEdge(source, EdgeOptions{ConnectionID: "with-initial-cap", MaxVideoBitratePerEdge: &cap})
	check(err)
	if state := first.transport.Output.State(); state.VideoBudget != int64(cap) {
		t.Fatalf("prepared edge did not start capped: %+v", state)
	}
	peer := newReceiver(t)
	defer peer.Close()
	connectEdgeToReceiver(t, first, peer)
	second, peer2, _ := connectedReceiver(t, engine, source, "inherit-cap")
	defer peer2.Close()
	plan, err := source.BeginFrame(time.Second)
	check(err)
	if !slices.Equal(plan.Active, []bool{true, false}) || plan.Bitrates[0] != cap ||
		source.memberships[first.transport] != source.memberships[second.transport] {
		t.Fatalf("two equally capped edges did not share slot 0: %+v", plan)
	}
	second.transport.OnCongestionStateChange(bwe.CongestionStateEarlyWarning, bwe.CongestionStateCongested, 6_000_000)
	second.transport.OnTransportCCFeedback(nil, &rtcp.TransportLayerCC{})
	plan, err = source.BeginFrame(2 * time.Second)
	check(err)
	if !slices.Equal(plan.Active, []bool{true, true}) || !slices.Equal(plan.Bitrates, []uint32{cap, 6_000_000}) ||
		source.memberships[first.transport].slot != 0 || source.memberships[second.transport].slot != 1 {
		t.Fatalf("actual congestion did not isolate the slower edge: %+v", plan)
	}
}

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

func TestSingleOriginalPreviewFollowsBestGroupAndReturnsToCeiling(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const ceiling, slowBudget, fastBudget = 20_000_000, 8_650_000, 19_790_000
	source, err := (&Engine{}).NewSource("vp8", 2, 1, nil)
	check(err)
	defer source.Close()
	check(source.SetFormat(0, 1920, 1080))
	check(source.ConfigureOutputs([]uint32{ceiling, ceiling}))
	base := source.media.Source
	preview, slow, fast := &groupTestConsumer{base}, &groupTestConsumer{base}, &groupTestConsumer{base}
	demands := []outputDemand{
		{consumer: preview, local: true},
		{consumer: slow, budget: slowBudget, active: true, lower: true},
		{consumer: fast, budget: fastBudget, lower: true},
	}
	var pts time.Duration
	plan := func(active ...bool) OutputPlan {
		t.Helper()
		pts += time.Second / 60
		check(source.beginGroupFrame(pts, time.Unix(100, 0).Add(pts)))
		value, err := source.planGroups(demands)
		check(err)
		if !slices.Equal(value.Active, active) {
			t.Fatalf("active outputs = %v, want %v", value.Active, active)
		}
		return value
	}
	recoverSlot := func(slot int) {
		t.Helper()
		check(source.WriteVideo(slot, encoded.Frame{Data: sfu.VP8KeyFrame8x8,
			PTS: pts, Duration: time.Second / 60, Recovery: true}))
	}
	if initial := plan(true, false); initial.Bitrates[0] != slowBudget {
		t.Fatalf("the first viewer did not set the base budget: %+v", initial)
	}
	demands[2].active = true
	split := plan(true, true)
	high := source.groups[1]
	if high == nil || split.Bitrates[0] != slowBudget || split.Bitrates[1] != fastBudget ||
		fast.CurrentSource() != base || source.groupRecovery.Swap(0)&2 == 0 {
		t.Fatalf("split did not prepare a recovery handoff: %+v", split)
	}
	recoverSlot(1)
	demands[0].active = true
	plan(true, true)
	if fast.CurrentSource() != high.media.Source || slow.CurrentSource() != base ||
		preview.CurrentSource() != base || source.memberships[preview] != high || source.groupRecovery.Swap(0)&2 == 0 {
		t.Fatal("preview did not prepare to join the higher-budget group during the split")
	}
	demands[1].active = false
	plan(true, true) // The preview still needs slot 0 until slot 1 supplies a keyframe.
	recoverSlot(1)
	consolidated := plan(false, true)
	if high.budget != fastBudget || consolidated.Bitrates[1] != uint32(high.media.CodecBudget(0, fastBudget)) ||
		preview.CurrentSource() != high.media.Source {
		t.Fatalf("slow viewer's departure changed the shared fast output: %+v", consolidated)
	}
	recoverSlot(1) // Slot 1 keeps producing with slot 0 dormant.
	demands[2].active = false
	returning := plan(true, true)
	if returning.Bitrates[0] != ceiling || source.groups[0].budget != ceiling ||
		preview.CurrentSource() != high.media.Source || source.groupRecovery.Swap(0)&1 == 0 {
		t.Fatalf("preview-only handoff did not restore the base ceiling: %+v", returning)
	}
	recoverSlot(0)
	if alone := plan(true, false); alone.Bitrates[0] != ceiling || preview.CurrentSource() != base {
		t.Fatalf("preview alone did not settle on the base at its ceiling: %+v", alone)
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
