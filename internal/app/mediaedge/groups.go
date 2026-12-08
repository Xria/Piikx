package mediaedge

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/diagnostics"
	"github.com/TNTcraftHIM/Piik/internal/media/encoded"
	"github.com/TNTcraftHIM/Piik/internal/media/forwarding"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

// Transport owns current attachment; this map owns only requested membership.
// An independent keyframe installs a requested source without replacing its PC.
type groupConsumer interface {
	CurrentSource() *forwarding.Source
	ReplaceSource(*forwarding.Source) error
}

type outputGroup struct {
	slot         int
	media        *forwarding.EncodedSource
	budget       uint32
	active       bool
	start        time.Duration
	clockPending bool
}

func (group *outputGroup) hasCurrent(consumer groupConsumer) bool {
	if agora, ok := consumer.(*AgoraConsumer); ok {
		return agora.slot.Load() == int32(group.slot)
	}
	return consumer.CurrentSource() == group.media.Source
}

type outputDemand struct {
	consumer groupConsumer
	budget   uint32
	active   bool
	lower    bool
	original bool
	local    bool
}

func (source *Source) groupForMedia(media *forwarding.Source) *outputGroup {
	for _, group := range source.groups {
		if group.media.Source == media {
			return group
		}
	}
	return nil
}

func (source *Source) collectDemands(edges []*Edge, publications []*Publication) []outputDemand {
	demands := make([]outputDemand, 0, len(edges)+len(publications)+len(source.agoras))
	ceiling := source.effectiveLayerBitrate(0)
	layered := len(source.formats) == 2
	for _, edge := range edges {
		state := edge.transport.Output.State()
		_, observed := edge.transport.TargetBitrate()
		active := edge.State() == webrtc.PeerConnectionStateConnected && state.VideoBudget > 0
		// A single original follows every remote budget from its first estimate,
		// as its ungrouped rendition did. Layered consumers join a lower output
		// only after feedback selects it.
		lower := active && !edge.local && (!layered || observed &&
			(state.Target == 0 || state.Current == 0 && !state.Paused || state.Paused && state.Prepare == 0))
		if lower && source.relay != nil && source.effectiveVideoCap > 0 && edge.transport.Output.MaxLayer().Spatial > 0 {
			// An explicit low-layer subscription or real downstream weakness
			// can start derivation. The ingress rate can lag a manual cap.
			lower = edge.transport.BandwidthLimited()
		}
		demands = append(demands, outputDemand{consumer: edge.transport, active: active, lower: lower,
			original: edge.transport.RequiredActiveCount() > 1,
			budget:   uint32(max(1000, min(state.VideoBudget, int64(ceiling)))), local: edge.local})
	}
	for _, publication := range publications {
		required := publication.RequiredActiveCount()
		active := required > 0
		budget := publication.LowestLayerBudget()
		// Zero is an exhausted residual allocation, not an unknown estimate.
		demands = append(demands, outputDemand{consumer: publication.transport, active: active, lower: active,
			original: required > 1,
			budget:   uint32(max(1000, min(budget, int64(ceiling))))})
	}
	for consumer := range source.agoras {
		demands = append(demands, consumer.demand(ceiling))
	}
	return demands
}

// Equal connection-level requests share one correction/adaptation owner. The
// group's RTP-to-codec conversion is applied once, not used as a membership key.
func (source *Source) planGroups(demands []outputDemand) (OutputPlan, error) {
	plan := OutputPlan{Active: make([]bool, len(source.outputBitrates)),
		Bitrates: append([]uint32(nil), source.outputBitrates...)}
	if len(plan.Bitrates) < 2 {
		return plan, errors.New("shared output groups need a second encoder slot")
	}
	// Layered sources keep a shared original in slot 1; a single original is
	// itself the rate-controlled base group and its groups follow from slot 1.
	layered := len(source.formats) == 2
	if source.groups == nil {
		source.groups = map[int]*outputGroup{0: {slot: 0, media: source.media, budget: source.effectiveLayerBitrate(0)}}
		source.memberships = make(map[groupConsumer]*outputGroup)
	}
	present := make(map[groupConsumer]bool, len(demands))
	hasLowerDemand, hasOriginalTransport, hasRemoteDemand := false, false, false
	for _, demand := range demands {
		present[demand.consumer] = true
		hasLowerDemand = hasLowerDemand || demand.active && demand.lower
		hasRemoteDemand = hasRemoteDemand || demand.active && !demand.local
		if layered {
			plan.Active[1] = plan.Active[1] || demand.active && demand.original
			if _, agora := demand.consumer.(*AgoraConsumer); !agora {
				hasOriginalTransport = hasOriginalTransport || demand.active && demand.original
			}
		}
	}
	if layered && source.effectiveVideoCap > 0 && hasRemoteDemand {
		ceiling := source.effectiveLayerBitrate(1)
		plan.Active[1] = plan.Active[1] && ceiling > 0 && source.outputBitrates[1] > 0
		if plan.Active[1] {
			plan.Bitrates[1] = uint32(max(1000, min(source.media.CodecBudget(1, int64(ceiling)), int64(source.outputBitrates[1]))))
		}
	}
	for consumer := range source.memberships {
		if !present[consumer] {
			delete(source.memberships, consumer)
		}
	}
	compatible := func(group *outputGroup, demand outputDemand) bool {
		for _, other := range demands {
			if other.active && other.lower && other.budget != demand.budget &&
				(group.hasCurrent(other.consumer) || source.memberships[other.consumer] == group) {
				return false
			}
		}
		return true
	}
	// Revalidate pending joins before they can prevent an incumbent from
	// adjusting in place. Membership order must not give stale demand priority.
	for _, demand := range demands {
		group := source.memberships[demand.consumer]
		if demand.active && demand.lower && group != nil && !group.hasCurrent(demand.consumer) && !compatible(group, demand) {
			delete(source.memberships, demand.consumer)
		}
	}
	// The previous frame's active bit alone may outlive its last handoff.
	inUse := func(group *outputGroup) bool {
		if group == nil || !group.active {
			return false
		}
		for _, demand := range demands {
			if demand.active && (group.hasCurrent(demand.consumer) || source.memberships[demand.consumer] == group) {
				return true
			}
		}
		return false
	}
	var preview groupConsumer
	var previewGroup *outputGroup
	for _, demand := range demands {
		if !layered && demand.active && demand.local {
			preview = demand.consumer
			continue
		}
		if !demand.active || !demand.lower {
			if source.memberships[demand.consumer] != nil {
				source.groupRecovery.Or(uint32(1) << (len(source.formats) - 1))
			}
			source.memberships[demand.consumer] = nil
			continue
		}
		var selected *outputGroup
		for slot := 0; slot < len(source.outputBitrates); slot++ {
			group := source.groups[slot]
			if group != nil && source.outputBitrates[slot] > 0 && group.budget == demand.budget {
				if !group.hasCurrent(demand.consumer) && !compatible(group, demand) {
					continue
				}
				if selected == nil || inUse(group) {
					selected = group
				}
				if inUse(group) {
					break
				}
			}
		}
		if selected == nil || !inUse(selected) {
			// A group's rates can change in place only when no other current or
			// requested member still needs a different budget.
			owned := []*outputGroup{source.memberships[demand.consumer], source.groupForMedia(demand.consumer.CurrentSource())}
			var ordered []*outputGroup
			for _, group := range owned {
				if inUse(group) {
					ordered = append(ordered, group)
				}
			}
			// Keep an owned live pipeline before reviving an inactive cached match.
			ordered = append(ordered, selected)
			ordered = append(ordered, owned...)
			for slot := 0; slot < len(source.outputBitrates); slot++ {
				if group := source.groups[slot]; group != nil {
					ordered = append(ordered, group)
				}
			}
			for _, group := range ordered {
				if group == nil {
					continue
				}
				if source.outputBitrates[group.slot] == 0 {
					continue
				}
				if compatible(group, demand) {
					selected = group
					break
				}
			}
		}
		if selected == nil {
			for slot := len(source.formats); slot < len(source.outputBitrates); slot++ {
				if source.groups[slot] == nil && source.outputBitrates[slot] > 0 {
					var err error
					selected, err = source.newGroup(slot)
					if err != nil {
						return plan, err
					}
					break
				}
			}
		}
		if selected == nil {
			// Existing delivery remains while a prepared split releases its old
			// membership. No timer, retry queue or temporary capacity exemption.
			continue
		}
		if selected.budget != demand.budget || source.memberships[demand.consumer] != selected {
			if slog.Default().Enabled(source.engine.ctx, slog.LevelDebug) {
				slog.Debug("encoding-group", "event", "demand", "slot", selected.slot, "budget", demand.budget,
					"sourceId", diagnostics.ID(fmt.Sprintf("%p", source)), "rtcPeerId", groupConsumerID(demand.consumer))
			}
		}
		selected.budget = demand.budget
		source.requestGroup(demand.consumer, selected)
		if !layered && (previewGroup == nil || selected.budget > previewGroup.budget ||
			selected.budget == previewGroup.budget && selected.slot < previewGroup.slot) {
			previewGroup = selected
		}
	}
	var previewOnly *outputGroup
	if preview != nil {
		// Preview shares the best remote encode and uses the base ceiling when alone.
		if previewGroup == nil && !hasLowerDemand {
			previewGroup = source.groups[0]
			if source.outputBitrates[0] == 0 {
				previewGroup = source.groupForMedia(preview.CurrentSource())
			}
			if previewGroup != nil {
				previewOnly = previewGroup
				previewGroup.budget = source.outputBitrates[previewGroup.slot]
			}
		}
		if previewGroup != nil {
			source.requestGroup(preview, previewGroup)
		}
	}
	lowCeiling := source.effectiveLayerBitrate(0)
	for _, group := range source.groups {
		active := layered && group.slot == 0 && hasOriginalTransport && !hasLowerDemand
		for _, demand := range demands {
			if !demand.active {
				continue
			}
			_, agora := demand.consumer.(*AgoraConsumer)
			if source.memberships[demand.consumer] == group ||
				group.hasCurrent(demand.consumer) && (agora || demand.lower || !demand.original || group.slot != 0) {
				active = true
			}
		}
		nextActive := active && source.outputBitrates[group.slot] > 0
		if nextActive && !group.active && source.relay != nil {
			group.clockPending = true
		}
		if group.active != nextActive {
			slog.Debug("encoding-group", "event", "activity", "slot", group.slot, "active", nextActive, "sourceId", diagnostics.ID(fmt.Sprintf("%p", source)))
		}
		group.active = nextActive
		plan.Active[group.slot] = group.active
		if group.active && group != previewOnly {
			budget := group.budget
			if source.effectiveVideoCap > 0 {
				budget = source.outputBitrates[group.slot]
				if hasRemoteDemand {
					budget = min(group.budget, lowCeiling, budget)
				}
			}
			plan.Bitrates[group.slot] = uint32(max(1000, min(group.media.CodecBudget(0, int64(budget)), int64(source.outputBitrates[group.slot]))))
		}
	}
	return plan, nil
}

func (source *Source) requestGroup(consumer groupConsumer, group *outputGroup) {
	if !group.active {
		group.start = source.inputPTS
	}
	if source.memberships[consumer] != group && !group.hasCurrent(consumer) {
		source.groupRecovery.Or(uint32(1) << group.slot)
	}
	source.memberships[consumer] = group
}

func (source *Source) newGroup(slot int) (*outputGroup, error) {
	info := source.media.TrackInfo()
	formats := make([]forwarding.LayerFormat, len(info.Layers))
	for layer, format := range info.Layers {
		formats[layer] = forwarding.LayerFormat{Width: format.Width, Height: format.Height, Bitrate: format.Bitrate}
	}
	formats[0].Bitrate = source.outputBitrates[slot]
	if source.effectiveVideoCap > 0 {
		formats[0].Bitrate = min(formats[0].Bitrate, source.effectiveLayerBitrate(0))
	}
	media, err := forwarding.NewEncodedSource(forwarding.SourceOptions{
		ID: string(source.media.TrackID()), StreamID: source.media.StreamID(), Codec: videoCodecs[source.codec],
		Formats: formats, MaxPackets: encoded.MaxPacketWindow,
		OnRTCP: func(layer int, packets []rtcp.Packet) {
			for _, packet := range packets {
				switch packet.(type) {
				case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
					if layer == 0 {
						source.requestLayerKeyFrame(slot)
					} else {
						source.requestLayerKeyFrame(1)
					}
				}
			}
		},
	})
	if err != nil {
		return nil, err
	}
	if source.relay != nil {
		media.UseSourceClock(source.media.Source, len(source.formats)-1)
	}
	media.SetLowestLayerRateControlled(true)
	group := &outputGroup{slot: slot, media: media, start: source.inputPTS, clockPending: source.relay != nil}
	if source.hasInput {
		if err = media.BeginFrame(source.inputPTS, source.inputAt); err != nil {
			media.Close()
			return nil, err
		}
	}
	source.groups[slot] = group
	return group, nil
}

func (source *Source) installGroup(group *outputGroup, original bool) {
	next := source.media.Source
	if group != nil {
		next = group.media.Source
	}
	for consumer, wanted := range source.memberships {
		if agora, ok := consumer.(*AgoraConsumer); ok {
			if !agora.isActive() || wanted != group {
				continue
			}
			if group != nil {
				_ = agora.ReplaceSource(next)
				agora.slot.Store(int32(group.slot))
			} else if original && agora.wantOriginal {
				_ = agora.ReplaceSource(next)
				agora.slot.Store(1)
			}
			continue
		}
		if wanted == group && (original || group != nil) && consumer.CurrentSource() != next {
			err := consumer.ReplaceSource(next)
			if slog.Default().Enabled(source.engine.ctx, slog.LevelDebug) {
				slot := -1
				if group != nil {
					slot = group.slot
				}
				slog.Debug("encoding-group", "event", "attachment", "slot", slot, "original", original,
					"sourceId", diagnostics.ID(fmt.Sprintf("%p", source)), "rtcPeerId", groupConsumerID(consumer), diagnostics.Error(err))
			}
		}
	}
}

func groupConsumerID(consumer groupConsumer) string {
	switch consumer := consumer.(type) {
	case *forwarding.Transport:
		return diagnostics.ID(consumer.PC.ID())
	case *forwarding.Publication:
		return diagnostics.ID(consumer.PC.ID())
	}
	return ""
}

func (source *Source) beginGroupFrame(pts time.Duration, at time.Time) error {
	if source.hasInput {
		// New groups inherit the established capture clock. Pipe arrival time
		// can change independently of the input timestamps.
		at = source.inputAt.Add(pts - source.inputPTS)
	} else if source.relay == nil && !source.inputAt.IsZero() && !at.IsZero() {
		// Capture generations can reset PTS while first-arrival latency changes.
		// Normalize their common origin beyond the last input by one RTP tick;
		// relay input already supplies its authoritative upstream clock.
		earliest := source.inputAt.Add(time.Second/videoClockRate + time.Nanosecond)
		if at.Before(earliest) {
			at = earliest
		}
	}
	if err := source.media.BeginFrame(pts, at); err != nil {
		return err
	}
	source.inputPTS, source.inputAt, source.hasInput = pts, at, true
	for slot, group := range source.groups {
		if slot != 0 {
			if err := group.media.BeginFrame(pts, at); err != nil {
				return err
			}
		}
	}
	return nil
}
