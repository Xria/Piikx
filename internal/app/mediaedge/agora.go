package mediaedge

import (
	"errors"
	"io"
	"sync/atomic"

	"github.com/TNTcraftHIM/Piik/internal/media/encoded"
	"github.com/TNTcraftHIM/Piik/internal/media/forwarding"
)

const MaxAgoraPicturePixels = 1920 * 1080

type AgoraCallbacks struct {
	OnVideo          func(frame encoded.Frame, width, height uint32)
	OnExceedsCeiling func(width, height uint32)
	OnUnavailable    func()
}

type AgoraConsumer struct {
	source    *Source
	audio     *AudioSource
	callbacks AgoraCallbacks
	current   atomic.Pointer[forwarding.Source]
	slot      atomic.Int32
	ceiling   atomic.Uint32
	target    atomic.Uint64 // Zero until observed. An observed budget is stored plus one.
	active    atomic.Bool
	closed    atomic.Bool

	wantOriginal bool // Protected by source.writeMu.
}

func (source *Source) AttachAgora(audio *AudioSource, ceilingBps uint32, callbacks AgoraCallbacks) (*AgoraConsumer, PublicationMedia, error) {
	if source == nil || source.codec != "h264" || ceilingBps < 1000 || audio != nil && audio.engine != source.engine {
		return nil, PublicationMedia{}, errors.New("invalid Agora publication input")
	}
	consumer := &AgoraConsumer{source: source, audio: audio, callbacks: callbacks}
	consumer.ceiling.Store(ceilingBps)
	consumer.current.Store(source.media.Source)
	consumer.slot.Store(-1)
	if len(source.formats) == 1 {
		consumer.slot.Store(0)
	}
	if err := source.attachAgora(consumer); err != nil {
		return nil, PublicationMedia{}, err
	}
	return consumer, consumer.Media(), nil
}

func (source *Source) attachAgora(consumer *AgoraConsumer) error {
	source.writeMu.Lock()
	defer source.writeMu.Unlock()
	if !source.agoraLayerAvailable(0) &&
		(len(source.formats) != 2 || !source.agoraLayerAvailable(1)) {
		return errors.New("Agora publication has no output within the picture ceiling")
	}
	if err := source.reserve(false); err != nil {
		return err
	}
	if consumer.audio != nil {
		if err := consumer.audio.reserve(false); err != nil {
			source.releaseReservation(false)
			return err
		}
	}

	source.mu.Lock()
	if source.closed || len(source.agoras) >= 2 {
		source.mu.Unlock()
		source.releaseReservation(false)
		if consumer.audio != nil {
			consumer.audio.releaseReservation(false)
		}
		return errors.New("Agora publication is unavailable")
	}
	if source.agoras == nil {
		source.agoras = make(map[*AgoraConsumer]struct{}, 2)
	}
	source.agoras[consumer] = struct{}{}
	source.mu.Unlock()
	return nil
}

func (consumer *AgoraConsumer) CurrentSource() *forwarding.Source { return consumer.current.Load() }

func (consumer *AgoraConsumer) ReplaceSource(next *forwarding.Source) error {
	if consumer.closed.Load() {
		return io.ErrClosedPipe
	}
	consumer.current.Store(next)
	return nil
}

func (consumer *AgoraConsumer) SetTargetBitrate(bps uint32) {
	consumer.target.Store(uint64(bps) + 1)
}

func (consumer *AgoraConsumer) SetCeiling(bps uint32) {
	consumer.ceiling.Store(max(1000, bps))
}

func (consumer *AgoraConsumer) SetActive(active bool) {
	consumer.active.Store(active)
}

func (consumer *AgoraConsumer) isActive() bool {
	return consumer.active.Load() && !consumer.closed.Load()
}

func (consumer *AgoraConsumer) RequestKeyFrame() {
	if consumer.closed.Load() {
		return
	}
	if slot := consumer.slot.Load(); slot >= 0 {
		consumer.source.requestLayerKeyFrame(int(slot))
	} else {
		consumer.source.RequestRecoveryFrame()
	}
}

func (consumer *AgoraConsumer) Media() PublicationMedia {
	source := consumer.source
	source.writeMu.Lock()
	slot := int(consumer.slot.Load())
	width, height := source.agoraDimensions(slot)
	if slot < 0 || source.failedOutput(int32(slot)) || !agoraPictureFits(width, height) {
		budget, observed := consumer.budget()
		slot = 0
		if consumer.prefersOriginal(budget, observed) {
			slot = 1
		}
		width, height = source.agoraDimensions(slot)
	}
	ceiling := consumer.effectiveCeiling()
	source.writeMu.Unlock()
	return PublicationMedia{
		Codec: "h264", Audio: consumer.audio != nil, AudioBitrate: consumer.audio.configuredBitrate(),
		Layers: []PublicationLayer{{Width: width, Height: height, Bitrate: ceiling}},
	}
}

func (consumer *AgoraConsumer) Close() error {
	consumer.close()
	return nil
}

func (consumer *AgoraConsumer) close() bool {
	source := consumer.source
	source.writeMu.Lock()
	if consumer.closed.Swap(true) {
		source.writeMu.Unlock()
		return false
	}
	source.mu.Lock()
	delete(source.agoras, consumer)
	source.mu.Unlock()
	delete(source.memberships, consumer)
	consumer.slot.Store(-1)
	source.releaseReservation(false)
	if consumer.audio != nil {
		consumer.audio.releaseReservation(false)
	}
	source.writeMu.Unlock()
	source.RequestRecoveryFrame()
	return true
}

func (consumer *AgoraConsumer) budget() (uint32, bool) {
	ceiling := consumer.effectiveCeiling()
	if target := consumer.target.Load(); target != 0 {
		return min(uint32(target-1), ceiling), true
	}
	return ceiling, false
}

// The source write lock also protects the ceiling used for layer selection.
func (consumer *AgoraConsumer) effectiveCeiling() uint32 {
	return limitedBitrate(consumer.ceiling.Load(), consumer.source.effectiveVideoCap)
}

func (consumer *AgoraConsumer) prefersOriginal(budget uint32, observed bool) bool {
	source := consumer.source
	if len(source.formats) != 2 || !source.agoraLayerAvailable(1) {
		return false
	}
	if !source.agoraLayerAvailable(0) {
		return true
	}
	threshold := uint64(92)
	if observed && consumer.wantOriginal {
		threshold = 85
	}
	ceiling := source.effectiveLayerBitrate(1)
	return ceiling > 0 && uint64(budget) >= uint64(ceiling)*threshold/100
}

func (consumer *AgoraConsumer) demand(ceiling uint32) outputDemand {
	budget, observed := consumer.budget()
	original := consumer.prefersOriginal(budget, observed)
	active := consumer.isActive()
	if active && original && !consumer.wantOriginal && consumer.slot.Load() != 1 {
		consumer.source.groupRecovery.Or(1 << 1)
	}
	consumer.wantOriginal = original && active
	return outputDemand{consumer: consumer, active: active, original: original && active,
		lower: !original && active, budget: max(1000, min(budget, ceiling))}
}

func agoraPictureFits(width, height uint32) bool {
	return uint64(width)*uint64(height) <= MaxAgoraPicturePixels
}

func (source *Source) agoraLayerAvailable(layer int) bool {
	width, height := source.agoraDimensions(layer)
	return layer < len(source.outputBitrates) && source.outputBitrates[layer] != 0 &&
		agoraPictureFits(width, height)
}

func (source *Source) agoraDimensions(slot int) (uint32, uint32) {
	if slot < 0 {
		return 0, 0
	}
	if slot < len(source.formats) {
		format := source.formats[slot].Load()
		return uint32(format >> 32), uint32(format)
	}
	if group := source.groups[slot]; group != nil {
		format := group.media.TrackInfo().Layers[0]
		return format.Width, format.Height
	}
	return 0, 0
}

// The write lock owns attachment and format snapshots. Deliveries only borrow
// the frame for the duration of the callback, which runs after the lock drops.
func (source *Source) agoraDeliveries(layer int, frame encoded.Frame) ([2]*AgoraConsumer, uint32, uint32) {
	var consumers [2]*AgoraConsumer
	if len(source.agoras) == 0 {
		return consumers, 0, 0
	}
	layered := len(source.formats) == 2
	group := source.groups[layer]
	if group != nil && (!group.active || frame.PTS < group.start) {
		return consumers, 0, 0
	}
	n := 0
	for consumer := range source.agoras {
		if !consumer.isActive() || consumer.slot.Load() != int32(layer) {
			continue
		}
		switch {
		case layered && layer == 1:
		case group != nil && consumer.CurrentSource() == group.media.Source:
		case !layered && source.groups == nil && layer == 0:
		default:
			continue
		}
		consumers[n] = consumer
		n++
	}
	width, height := source.agoraDimensions(layer)
	return consumers, width, height
}
