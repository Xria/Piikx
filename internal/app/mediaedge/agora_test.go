package mediaedge

import (
	"encoding/binary"
	"slices"
	"testing"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/app/nativeaudio"
	"github.com/TNTcraftHIM/Piik/internal/media/encoded"
)

func agoraCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func agoraSource(t *testing.T, formats [][2]uint32, bitrates ...uint32) *Source {
	t.Helper()
	source, err := (&Engine{}).NewSource("h264", 4, len(formats), nil)
	agoraCheck(t, err)
	t.Cleanup(func() { _ = source.Close() })
	agoraCheck(t, source.ConfigureOutputs(bitrates))
	for slot, format := range formats {
		agoraCheck(t, source.SetFormat(slot, format[0], format[1]))
	}
	return source
}

func agoraPlan(t *testing.T, source *Source, active ...bool) OutputPlan {
	t.Helper()
	plan, err := source.BeginFrame(source.inputPTS + time.Second/30)
	agoraCheck(t, err)
	if !slices.Equal(plan.Active, active) {
		t.Fatalf("active encoders = %v, want %v", plan.Active, active)
	}
	return plan
}

func agoraFrame(t *testing.T, source *Source, slot int, key bool) {
	t.Helper()
	nal := byte(0x41)
	if key {
		nal = 0x65
	}
	agoraCheck(t, source.WriteVideo(slot, encoded.Frame{Data: []byte{0, 0, 0, 1, nal, 0x80},
		PTS: source.inputPTS, Duration: time.Second / 30, Recovery: key}))
}

func TestAgoraSingleOutputSharingAndSplit(t *testing.T) {
	source := agoraSource(t, [][2]uint32{{1920, 1080}}, 10_000_000, 10_000_000)
	var fastFrames, slowFrames int
	fast, media, err := source.AttachAgora(nil, 8_000_000, AgoraCallbacks{OnVideo: func(_ encoded.Frame, w, h uint32) {
		if w != 1920 || h != 1080 {
			t.Errorf("fast frame dimensions %dx%d", w, h)
		}
		fastFrames++
	}})
	agoraCheck(t, err)
	if media.Codec != "h264" || media.Audio || !slices.Equal(media.Layers, []PublicationLayer{
		{Width: 1920, Height: 1080, Bitrate: 8_000_000},
	}) {
		t.Fatalf("initial Agora media = %+v", media)
	}
	fast.SetActive(true)
	agoraPlan(t, source, true, false)
	agoraFrame(t, source, 0, true)

	slow, _, err := source.AttachAgora(nil, 8_000_000, AgoraCallbacks{OnVideo: func(_ encoded.Frame, _, _ uint32) { slowFrames++ }})
	agoraCheck(t, err)
	slow.SetActive(true)
	agoraPlan(t, source, true, false)
	agoraFrame(t, source, 0, true)
	if fastFrames != 2 || slowFrames != 1 || source.memberships[fast] != source.memberships[slow] {
		t.Fatal("equal budgets did not share slot zero")
	}
	if third, _, err := source.AttachAgora(nil, 8_000_000, AgoraCallbacks{}); err == nil || third != nil {
		t.Fatal("third Agora rotation member attached")
	}

	slow.SetTargetBitrate(3_000_000)
	split := agoraPlan(t, source, true, true)
	if split.Bitrates[1] != 3_000_000 || len(source.groups) != 2 || slow.slot.Load() != 0 {
		t.Fatalf("second group wasn't prepared at the target rate: %+v", split)
	}
	agoraFrame(t, source, 0, false)
	agoraFrame(t, source, 1, true)
	if fastFrames != 3 || slowFrames != 3 || slow.slot.Load() != 1 {
		t.Fatalf("IDR did not install new slot: %d %d slot=%d", fastFrames, slowFrames, slow.slot.Load())
	}
	slow.RequestKeyFrame()
	if source.groupRecovery.Load() != 1<<1 {
		t.Fatalf("keyframe request routed to mask %b", source.groupRecovery.Load())
	}
	agoraPlan(t, source, true, true)
	agoraFrame(t, source, 0, false)
	agoraFrame(t, source, 1, false)
	if fastFrames != 4 || slowFrames != 4 {
		t.Fatal("split encoders delivered to the wrong consumer")
	}
	slow.SetActive(false)
	agoraPlan(t, source, true, false)
}

func TestAgoraUngroupedDemand(t *testing.T) {
	source := agoraSource(t, [][2]uint32{{1280, 720}}, 4_000_000)
	calls := 0
	consumer, _, err := source.AttachAgora(nil, 3_000_000, AgoraCallbacks{
		OnVideo: func(encoded.Frame, uint32, uint32) { calls++ },
	})
	agoraCheck(t, err)
	consumer.SetTargetBitrate(2_000_000)
	consumer.SetActive(true)
	if plan := agoraPlan(t, source, true); plan.Bitrates[0] != 2_000_000 {
		t.Fatalf("ungrouped bitrate = %d", plan.Bitrates[0])
	}
	agoraFrame(t, source, 0, true)
	consumer.SetActive(false)
	agoraPlan(t, source, false)
	if calls != 1 {
		t.Fatalf("delivery count = %d", calls)
	}
}

func TestAgoraOriginalHysteresis(t *testing.T) {
	source := agoraSource(t, [][2]uint32{{1280, 720}, {1920, 1080}}, 4_000_000, 6_500_000)
	var heights []uint32
	consumer, media, err := source.AttachAgora(nil, 6_500_000, AgoraCallbacks{OnVideo: func(_ encoded.Frame, _, h uint32) {
		heights = append(heights, h)
	}})
	agoraCheck(t, err)
	if media.Layers[0].Height != 1080 {
		t.Fatalf("initial selected layer: %+v", media)
	}
	consumer.SetActive(true)
	agoraPlan(t, source, false, true)
	agoraFrame(t, source, 1, true)
	for _, target := range []uint32{6_480_000, 6_500_000, 5_525_000} {
		consumer.SetTargetBitrate(target)
		agoraPlan(t, source, false, true)
	}
	consumer.SetTargetBitrate(5_524_999)
	agoraPlan(t, source, true, false)
	agoraFrame(t, source, 0, false)
	agoraPlan(t, source, true, false)
	agoraFrame(t, source, 0, true)
	if consumer.slot.Load() != 0 || consumer.Media().Layers[0].Height != 720 {
		t.Fatal("lower keyframe did not install lower layer")
	}
	consumer.SetTargetBitrate(5_979_999)
	agoraPlan(t, source, true, false)
	consumer.SetTargetBitrate(5_980_000)
	agoraPlan(t, source, true, true)
	agoraFrame(t, source, 1, true)
	agoraPlan(t, source, false, true)
	if consumer.slot.Load() != 1 || !slices.Equal(heights, []uint32{1080, 720, 1080}) {
		t.Fatalf("layer handoff frames = %v, slot=%d", heights, consumer.slot.Load())
	}
}

func TestAgoraKeepsOriginalAtManualUploadLimit(t *testing.T) {
	source := agoraSource(t, [][2]uint32{{960, 540}, {1920, 1080}}, 5_000_000, 20_000_000)
	consumer, _, err := source.AttachAgora(nil, 20_000_000, AgoraCallbacks{})
	agoraCheck(t, err)
	consumer.SetActive(true)
	agoraPlan(t, source, false, true)
	agoraFrame(t, source, 1, true)
	agoraCheck(t, source.SetUploadLimit(12_000_000))
	consumer.SetTargetBitrate(12_000_000)
	agoraPlan(t, source, false, true)
	if layer := consumer.Media().Layers[0]; layer.Height != 1080 || layer.Bitrate != 12_000_000 {
		t.Fatalf("manual cap selected a different picture: %+v", layer)
	}
}

func TestAgoraPixelCeiling(t *testing.T) {
	single := agoraSource(t, [][2]uint32{{2560, 1440}}, 10_000_000)
	if _, _, err := single.AttachAgora(nil, 9_000_000, AgoraCallbacks{}); err == nil {
		t.Fatal("attached 1440p single output")
	}
	source := agoraSource(t, [][2]uint32{{1280, 720}, {2560, 1440}}, 4_000_000, 10_000_000)
	var delivered []uint32
	consumer, media, err := source.AttachAgora(nil, 10_000_000, AgoraCallbacks{
		OnVideo: func(_ encoded.Frame, _, h uint32) { delivered = append(delivered, h) },
	})
	agoraCheck(t, err)
	if media.Layers[0].Height != 720 {
		t.Fatalf("wrong initial selected layer: %+v", media)
	}
	consumer.SetActive(true)
	consumer.SetTargetBitrate(10_000_000)
	agoraPlan(t, source, true, false)
	agoraFrame(t, source, 1, true)
	agoraFrame(t, source, 0, true)
	if !slices.Equal(delivered, []uint32{720}) {
		t.Fatalf("1440p reached Agora: %v", delivered)
	}

	resized := agoraSource(t, [][2]uint32{{1920, 1080}}, 10_000_000)
	var dimensions [2]uint32
	var victim *AgoraConsumer
	victim, _, err = resized.AttachAgora(nil, 8_000_000, AgoraCallbacks{
		OnVideo: func(_ encoded.Frame, _, h uint32) { delivered = append(delivered, h) },
		OnExceedsCeiling: func(w, h uint32) {
			dimensions = [2]uint32{w, h}
			if !resized.writeMu.TryLock() {
				t.Fatal("ceiling callback held the source write lock")
			}
			resized.writeMu.Unlock()
			_ = victim.Close()
		},
	})
	agoraCheck(t, err)
	victim.SetActive(true)
	agoraPlan(t, resized, true)
	agoraFrame(t, resized, 0, true)
	agoraCheck(t, resized.SetFormat(0, 2560, 1440))
	agoraPlan(t, resized, true)
	agoraFrame(t, resized, 0, true)
	if dimensions != [2]uint32{2560, 1440} || !slices.Equal(delivered, []uint32{720, 1080}) {
		t.Fatalf("resize dimensions=%v, deliveries=%v", dimensions, delivered)
	}
}

func TestAgoraLayerUnavailable(t *testing.T) {
	source := agoraSource(t, [][2]uint32{{1280, 720}, {1920, 1080}}, 4_000_000, 6_500_000)
	audio, err := source.engine.NewAudioSource(2, 128_000)
	agoraCheck(t, err)
	t.Cleanup(func() { _ = audio.Close() })
	unavailable, survivor := 0, 0
	high, media, err := source.AttachAgora(audio, 6_500_000, AgoraCallbacks{OnUnavailable: func() {
		unavailable++
		if !source.writeMu.TryLock() {
			t.Fatal("unavailable callback held the source write lock")
		}
		source.writeMu.Unlock()
	}})
	agoraCheck(t, err)
	if !media.Audio || media.AudioBitrate != 128_000 {
		t.Fatalf("incorrect audio media: %+v", media)
	}
	low, _, err := source.AttachAgora(audio, 2_000_000, AgoraCallbacks{OnVideo: func(encoded.Frame, uint32, uint32) { survivor++ }})
	agoraCheck(t, err)
	high.SetActive(true)
	low.SetActive(true)
	agoraPlan(t, source, true, true)
	agoraFrame(t, source, 1, true)
	agoraFrame(t, source, 0, true)
	retire, err := source.MarkLayerUnavailable(1)
	agoraCheck(t, err)
	if unavailable != 0 || high.closed.Load() {
		t.Fatal("source retired consumers before cleanup")
	}
	retire()
	retire()
	if unavailable != 1 || !high.closed.Load() || low.closed.Load() || audio.reservations != 1 {
		t.Fatal("retirement did not release only the affected consumer")
	}
	agoraPlan(t, source, true, false)
	agoraFrame(t, source, 0, false)
	agoraCheck(t, source.Close())
	if survivor != 2 || !low.closed.Load() || audio.reservations != 0 {
		t.Fatal("healthy output or shutdown reservation was lost")
	}
}

func TestPCMConsumerReceivesGainAdjustedSamples(t *testing.T) {
	audio, err := (&Engine{}).NewAudioSource(2, 128_000)
	agoraCheck(t, err)
	defer audio.Close()
	pcm := make([]byte, nativeaudio.FrameBytes)
	for offset := 0; offset < len(pcm); offset += 2 {
		binary.LittleEndian.PutUint16(pcm[offset:], 1000)
	}
	agoraCheck(t, audio.SetVolume(0.5))
	var frames [][]byte
	unregister := audio.RegisterPCMConsumer(func(samples []byte, duration time.Duration) {
		if duration != 20*time.Millisecond {
			t.Errorf("PCM duration = %v", duration)
		}
		frames = append(frames, slices.Clone(samples))
	})
	agoraCheck(t, audio.WritePCMWithDropped(pcm, 20*time.Millisecond, 1))
	agoraCheck(t, audio.WritePCM(pcm, 20*time.Millisecond))
	unregister()
	unregister()
	agoraCheck(t, audio.WritePCM(pcm, 20*time.Millisecond))
	if len(frames) != 2 || binary.LittleEndian.Uint16(frames[0]) != 999 ||
		binary.LittleEndian.Uint16(frames[0][len(pcm)-2:]) != 500 ||
		binary.LittleEndian.Uint16(frames[1]) != 500 || binary.LittleEndian.Uint16(pcm) != 1000 {
		t.Fatal("tap did not receive the shared gain ramp and steady PCM")
	}
	audio.RegisterPCMConsumer(func([]byte, time.Duration) { t.Fatal("closed tap was called") })
	agoraCheck(t, audio.Close())
	if len(audio.pcmConsumers) != 0 {
		t.Fatal("audio close retained PCM taps")
	}
}
