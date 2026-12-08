package mediaedge

import (
	"errors"
	"io"
	"log/slog"

	"github.com/TNTcraftHIM/Piik/internal/app/nativecapture"
)

// SetUploadLimit changes this source's shared per-edge video ceiling in place.
// The capture generation's output bounds remain owned by ConfigureOutputs.
func (source *Source) SetUploadLimit(cap uint32) error {
	if cap != 0 && cap < 1000 {
		return errors.New("native video upload cap is invalid")
	}
	source.writeMu.Lock()
	defer source.writeMu.Unlock()
	source.mu.Lock()
	defer source.mu.Unlock()
	if source.closed {
		return io.ErrClosedPipe
	}
	if cap == source.effectiveVideoCap {
		return nil
	}
	source.effectiveVideoCap = cap
	if err := source.updateLayerCeilingsLocked(true); err != nil {
		return err
	}
	for edge, local := range source.edges {
		if !local {
			edge.transport.SetCap(int64(cap))
		}
	}
	for publication := range source.publications {
		publication.transport.SetCap(int64(cap))
	}
	return nil
}

func (source *Source) UploadLimit() uint32 {
	source.mu.Lock()
	defer source.mu.Unlock()
	return source.effectiveVideoCap
}

func (source *Source) initialUploadLimit(options EdgeOptions) (int64, error) {
	if options.Local {
		return 0, nil
	}
	if options.MaxVideoBitratePerEdge != nil {
		// The page distributes a single even share for this source's remote
		// transports. A prepare request can carry the latest share itself.
		if err := source.SetUploadLimit(*options.MaxVideoBitratePerEdge); err != nil {
			return 0, err
		}
	}
	return int64(source.UploadLimit()), nil
}

func limitedBitrate(bitrate, cap uint32) uint32 {
	if cap > 0 {
		return min(bitrate, cap)
	}
	return bitrate
}

func splitDualLayerBudget(originalHigh, originalLow, cap uint32) (high, low uint32) {
	if uint64(originalHigh)+uint64(originalLow) <= uint64(cap) {
		return originalHigh, originalLow
	}
	lowTarget := max(150_000, cap/5/1000*1000)
	low = max(1000, min(originalLow, lowTarget, cap/2/1000*1000))
	high = min(originalHigh, (cap-low)/1000*1000)
	return high, low
}

// updateLayerCeilingsLocked requires writeMu and mu. Publish metadata before
// changing any transport cap so a warm original survives the old rate window.
func (source *Source) updateLayerCeilingsLocked(capChanged bool) error {
	cap := source.effectiveVideoCap
	if source.closed || (cap == 0 && !capChanged) {
		return nil
	}
	previous := source.media.TrackInfo().Layers
	bitrates := make([]uint32, len(previous))
	for layer, info := range previous {
		switch {
		case layer < len(source.outputBitrates):
			bitrates[layer] = source.outputBitrates[layer]
			if bitrates[layer] == 0 {
				// A failed output retains its last declaration. Availability
				// and the physical failure marker still own retirement.
				bitrates[layer] = info.Bitrate
			}
		case source.relayProfile != nil:
			bitrates[layer] = source.relayProfile.Bitrate
		default:
			// A received original can have no declared sender bitrate.
			bitrates[layer] = nativecapture.MaxVideoBitrate
		}
	}
	bitrates[0] = limitedBitrate(bitrates[0], cap)
	dual := false
	if len(bitrates) == 2 {
		for publication := range source.publications {
			dual = dual || publication.RequiredActiveCount() > 1
		}
	}
	if len(bitrates) == 2 && cap > 0 {
		if dual {
			bitrates[1], bitrates[0] = splitDualLayerBudget(bitrates[1], bitrates[0], cap)
		} else {
			bitrates[1] = min(bitrates[1], cap)
			bitrates[0] = max(1000, min(bitrates[0], bitrates[1], max(150_000, bitrates[1]/4))/1000*1000)
		}
	}
	// At a cap below 2 kbps the split has no high output. Its RTP metadata
	// still requires a positive declaration. The plan gates that encoder.
	disabledHigh := dual && bitrates[1] == 0
	changed := capChanged || disabledHigh != source.uploadHighDisabled
	source.uploadHighDisabled = disabledHigh
	for layer, bitrate := range bitrates {
		bitrates[layer] = max(1000, bitrate)
		changed = changed || bitrates[layer] != previous[layer].Bitrate
	}
	if err := source.media.UpdateLayerBitrates(bitrates); err != nil {
		return err
	}
	low := bitrates[0]
	for slot, group := range source.groups {
		if slot == 0 || source.outputBitrates[slot] == 0 {
			continue
		}
		bitrates[0] = source.outputBitrates[slot]
		if cap > 0 {
			bitrates[0] = min(bitrates[0], low)
		}
		if err := group.media.UpdateLayerBitrates(bitrates); err != nil {
			return err
		}
	}
	if changed {
		high := bitrates[len(bitrates)-1]
		if disabledHigh {
			high = 0
		} else if len(bitrates) == 1 {
			high = low
		}
		slog.Debug("native-upload-limit", "effectiveVideoCap", cap, "effHigh", high, "effLow", low, "sfuDualLayer", dual)
	}
	return nil
}

// effectiveLayerBitrate is read under writeMu, alongside the output plan.
func (source *Source) effectiveLayerBitrate(layer int) uint32 {
	if layer == 1 && source.uploadHighDisabled {
		return 0
	}
	if source.effectiveVideoCap == 0 && layer < len(source.outputBitrates) && source.outputBitrates[layer] > 0 {
		return source.outputBitrates[layer]
	}
	return source.media.TrackInfo().Layers[layer].Bitrate
}
