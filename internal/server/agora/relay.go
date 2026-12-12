package agora

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/server/protocol"
	"github.com/TNTcraftHIM/Piik/internal/server/sfu"
	"github.com/pion/webrtc/v4"
)

// Level is the Agora audience latency level the Host chose for a share.
type Level int

const (
	// LevelEconomy bills audiences as 极速直播 viewers: about half the quota,
	// with higher latency.
	LevelEconomy Level = 1
	// LevelRealtime bills audiences as 互动直播 viewers, with ultra-low latency.
	LevelRealtime Level = 2
)

const (
	tokenLifetime = 10 * time.Minute
	tickInterval  = 10 * time.Second
	saveInterval  = time.Minute
)

// ErrExhausted refuses new or renewed credentials once the month's budget is spent.
var ErrExhausted = errors.New("Agora relay budget is spent for this month")

// ErrInvalidQuota rejects a stale month or remaining minutes outside the site budget.
var ErrInvalidQuota = errors.New("invalid Agora month or remaining minutes")

// ErrPictureTooLarge rejects Agora publications that exceed the 1080p billing tier.
var ErrPictureTooLarge = errors.New("Agora publication exceeds 1080p pixel ceiling")

const maxPicturePixels = 1920 * 1080

var errNoWebRTC = errors.New("an Agora relay connection has no server WebRTC peer")

// Media is the embedded runtime the relay wraps. Calls for connections the
// relay does not carry, and all voice, reach it unchanged.
type Media interface {
	sfu.Runtime
	sfu.VoiceRuntime
	RetirePublication(sfu.ResourceFence, string) func() error
}

// Options configures one relay for the process lifetime.
type Options struct {
	AppID, Certificate string
	MonthlyMinutes     int
	UsagePath          string
	// Exhausted runs asynchronously, without relay locks, each time
	// the month's budget becomes spent.
	Exhausted func()
	Logger    *slog.Logger
	// Now is for tests; it defaults to time.Now.
	Now func() time.Time
}

type facetKey struct {
	fence        sfu.ResourceFence
	connectionID string
}

// publication is one Host picture facet carried by an Agora channel.
type publication struct {
	key     facetKey
	level   Level
	channel string
	uid     uint32
	secret  string
	salt    string
	ready   bool
	pixels  int
	charge  *charge
}

type subscription struct {
	publication  *publication
	viewerPeerID string
	// logicalConnectionID is the room edge's connection; connectionID is the
	// picture connection named in the Viewer's sfu-config. They are equal
	// outside room media.
	logicalConnectionID, connectionID string
	uid                               uint32
	charge                            *charge
}

// Relay carries the picture of SFU edges for shares whose Host chose Agora.
// Room authority still admits, fences and retires every resource; the relay
// only issues join credentials, meters them, and answers the physical video
// calls that an Agora connection does not need.
type Relay struct {
	inner   Media
	options Options
	logger  *slog.Logger

	mu            sync.Mutex
	facets        map[facetKey]*publication
	current       map[sfu.ResourceFence]*publication
	subscriptions map[*subscription]struct{}
	pausedRooms   map[string]time.Time
	meter         *meter
	observeUsage  func(Snapshot, time.Time)

	stop chan struct{}
	done chan struct{}
}

// New starts the relay's meter. Close stops it and saves the month.
func New(inner Media, options Options) *Relay {
	if options.Now == nil {
		options.Now = time.Now
	}
	logger := options.Logger
	if logger == nil {
		logger = slog.Default()
	}
	relay := &Relay{
		inner: inner, options: options, logger: logger,
		facets:        map[facetKey]*publication{},
		current:       map[sfu.ResourceFence]*publication{},
		subscriptions: map[*subscription]struct{}{},
		pausedRooms:   map[string]time.Time{},
		meter:         newMeter(options.UsagePath, options.MonthlyMinutes, options.Now()),
		stop:          make(chan struct{}),
		done:          make(chan struct{}),
	}
	if err := relay.meter.loadFailed; err != nil {
		logger.Error("Agora relay usage is unreadable; the relay stays off this month", "errorType", errorType(err))
	}
	go relay.run()
	return relay
}

func (r *Relay) run() {
	defer close(r.done)
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			r.tick()
		}
	}
}

func (r *Relay) tick() {
	r.mu.Lock()
	now := r.options.Now()
	spent := r.accrueLocked(now)
	defer r.finishAccrual(spent)
	if !spent && now.Sub(r.meter.persisted) >= saveInterval {
		r.saveLocked(now)
	}
}

func (r *Relay) accrueLocked(now time.Time) bool {
	spent := r.meter.accrue(now)
	if spent {
		r.saveLocked(now)
	}
	r.observeLocked(now, spent)
	return spent
}

func (r *Relay) observeLocked(now time.Time, spent bool) {
	if r.observeUsage != nil {
		r.observeUsage(r.meter.snapshotLocked(""), now)
	}
	if spent {
		r.logger.Warn("Agora relay budget is spent; Agora shares switch to P2P", "standardMinutes", int(r.meter.used/60))
	}
}

// SetUsageObserver attaches an optional observer to existing metering updates.
// The observer runs under the relay lock and must not block or do I/O.
func (r *Relay) SetUsageObserver(observe func(Snapshot, time.Time)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.observeUsage = observe
}

func (r *Relay) finishAccrual(spent bool) {
	r.mu.Unlock()
	if spent && r.options.Exhausted != nil {
		go r.options.Exhausted()
	}
}

func (r *Relay) saveLocked(now time.Time) {
	if err := r.meter.save(now); err != nil {
		r.logger.Error("Agora relay usage could not be saved", "errorType", errorType(err))
	}
}

// Close stops metering and saves the month, still charging live connections.
func (r *Relay) Close() error {
	select {
	case <-r.stop:
		return nil
	default:
	}
	close(r.stop)
	<-r.done
	r.mu.Lock()
	now := r.options.Now()
	defer r.finishAccrual(r.accrueLocked(now))
	return r.meter.save(now)
}

// Exhausted reports whether this month's budget is spent.
func (r *Relay) Exhausted() bool {
	r.mu.Lock()
	defer r.finishAccrual(r.accrueLocked(r.options.Now()))
	return r.meter.exhausted
}

// Usage reports this month's metered state and what one share generation spent.
func (r *Relay) Usage(shareGeneration string) Snapshot {
	r.mu.Lock()
	spent := r.accrueLocked(r.options.Now())
	usage := r.meter.snapshotLocked(shareGeneration)
	r.finishAccrual(spent)
	return usage
}

// CorrectRemaining sets a new monthly baseline at the instant of correction.
func (r *Relay) CorrectRemaining(month string, minutes int) (Snapshot, error) {
	r.mu.Lock()
	now := r.options.Now()
	spent, err := r.meter.correctRemaining(now, month, minutes)
	defer r.finishAccrual(spent)
	if err == nil || spent {
		r.observeLocked(now, spent)
	}
	return r.meter.snapshotLocked(""), err
}

// Host returns the Host's join description for a picture facet, carrying the
// facet on Agora from its first call. Later calls renew the token.
func (r *Relay) Host(fence sfu.ResourceFence, connectionID string, level Level) (*protocol.AgoraConfig, error) {
	r.mu.Lock()
	now := r.options.Now()
	defer r.finishAccrual(r.accrueLocked(now))
	if r.meter.exhausted {
		return nil, ErrExhausted
	}
	key := facetKey{fence: fence, connectionID: connectionID}
	facet := r.facets[key]
	if facet == nil {
		facet = &publication{key: key, level: level, channel: randomHex(16), uid: randomUID(0),
			secret: randomHex(24), salt: base64.StdEncoding.EncodeToString(randomBytes(32))}
		config, err := r.configLocked(facet, facet.uid, true, now)
		if err != nil {
			return nil, err
		}
		facet.charge = r.meter.start(facet.key.fence.ShareGeneration, func(time.Time) float64 { return 1 }, now)
		r.facets[key] = facet
		r.current[fence] = facet
		return config, nil
	}
	return r.renewLocked(facet.charge, facet, facet.uid, true, now)
}

// Viewer returns the join description for a subscription to the fence's
// Agora facet, or nil when the fence's picture is not carried by Agora.
// fence.ConnectionID names the room edge; connectionID the picture connection.
func (r *Relay) Viewer(fence sfu.SubscriptionFence, connectionID string) (*protocol.AgoraConfig, error) {
	r.mu.Lock()
	now := r.options.Now()
	defer r.finishAccrual(r.accrueLocked(now))
	if r.meter.exhausted {
		return nil, ErrExhausted
	}
	facet := r.current[fence.ResourceFence]
	if facet == nil {
		return nil, nil
	}
	entry := r.subscriptionLocked(fence, connectionID)
	if entry == nil || entry.publication != facet {
		uid := r.viewerUIDLocked(facet)
		config, err := r.configLocked(facet, uid, false, now)
		if err != nil {
			return nil, err
		}
		if entry != nil {
			r.endSubscriptionLocked(entry, now)
		}
		entry = &subscription{publication: facet, viewerPeerID: fence.ViewerPeerID,
			logicalConnectionID: fence.ConnectionID, connectionID: connectionID, uid: uid}
		entry.charge = r.meter.start(facet.key.fence.ShareGeneration,
			func(from time.Time) float64 { return r.viewerRateLocked(facet, from) }, now)
		r.subscriptions[entry] = struct{}{}
		return config, nil
	}
	return r.renewLocked(entry.charge, facet, entry.uid, false, now)
}

func (r *Relay) viewerUIDLocked(facet *publication) uint32 {
	used := make(map[uint32]bool)
	for entry := range r.subscriptions {
		if entry.publication == facet {
			used[entry.uid] = true
		}
	}
	for {
		if uid := randomUID(facet.uid); !used[uid] {
			return uid
		}
	}
}

func (r *Relay) RenewHost(fence sfu.ResourceFence, connectionID string) (*protocol.AgoraConfig, error) {
	r.mu.Lock()
	now := r.options.Now()
	defer r.finishAccrual(r.accrueLocked(now))
	if r.meter.exhausted {
		return nil, ErrExhausted
	}
	facet := r.current[fence]
	if facet == nil || facet.key.connectionID != connectionID {
		return nil, nil
	}
	return r.renewLocked(facet.charge, facet, facet.uid, true, now)
}

func (r *Relay) RenewViewer(fence sfu.SubscriptionFence, connectionID string) (*protocol.AgoraConfig, error) {
	r.mu.Lock()
	now := r.options.Now()
	defer r.finishAccrual(r.accrueLocked(now))
	if r.meter.exhausted {
		return nil, ErrExhausted
	}
	entry := r.subscriptionLocked(fence, connectionID)
	if entry == nil || entry.publication != r.current[fence.ResourceFence] {
		return nil, nil
	}
	return r.renewLocked(entry.charge, entry.publication, entry.uid, false, now)
}

// viewerRateLocked bills the picture until a pause has outlasted the Host's
// withdrawal. The Host pauses before the server learns of it, so its
// withdrawal is never later than this server-side release.
func (r *Relay) viewerRateLocked(facet *publication, from time.Time) float64 {
	if pausedAt, paused := r.pausedRooms[facet.key.fence.RoomID]; paused &&
		!from.Before(pausedAt.Add(pausedPictureRelease)) {
		return audioCoefficient(facet.level)
	}
	return coefficient(facet.level, facet.pixels)
}

// SetRoomPaused records the room share's pause state. Repeating the current
// state keeps the original pause time.
func (r *Relay) SetRoomPaused(roomID string, paused bool) {
	r.mu.Lock()
	now := r.options.Now()
	spent := r.accrueLocked(now)
	if _, already := r.pausedRooms[roomID]; paused && !already {
		r.pausedRooms[roomID] = now
	} else if !paused {
		delete(r.pausedRooms, roomID)
	}
	r.finishAccrual(spent)
}

// Carries reports whether the relay carries this Host picture connection.
func (r *Relay) Carries(fence sfu.ResourceFence, connectionID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.facets[facetKey{fence: fence, connectionID: connectionID}] != nil
}

// renewLocked issues a fresh token for a live participant and extends its charge.
func (r *Relay) renewLocked(entry *charge, facet *publication, uid uint32, host bool, now time.Time) (*protocol.AgoraConfig, error) {
	config, err := r.configLocked(facet, uid, host, now)
	if err == nil {
		r.meter.renew(entry, now)
	}
	return config, err
}

func (r *Relay) configLocked(facet *publication, uid uint32, host bool, now time.Time) (*protocol.AgoraConfig, error) {
	token, err := tokenRequest{
		appID: r.options.AppID, certificate: r.options.Certificate, channel: facet.channel,
		uid: uid, publisher: host, issuedAt: uint32(now.Unix()), salt: 1 + randomUID(0)%99_999_998,
		lifetime: uint32(tokenLifetime / time.Second),
	}.build()
	if err != nil {
		return nil, err
	}
	return &protocol.AgoraConfig{
		AppID: r.options.AppID, Channel: facet.channel, UID: protocol.Int(uid), Token: token,
		Codec: "h264", PublisherUID: protocol.Int(facet.uid), AudienceLevel: protocol.Int(facet.level),
		Encryption: protocol.AgoraEncryption{Secret: facet.secret, Salt: facet.salt},
	}, nil
}

func (r *Relay) subscriptionLocked(fence sfu.SubscriptionFence, connectionID string) *subscription {
	for entry := range r.subscriptions {
		if entry.publication.key.fence == fence.ResourceFence && entry.viewerPeerID == fence.ViewerPeerID &&
			entry.logicalConnectionID == fence.ConnectionID && entry.connectionID == connectionID {
			return entry
		}
	}
	return nil
}

func (r *Relay) endSubscriptionLocked(entry *subscription, now time.Time) {
	r.meter.stop(entry.charge, now)
	delete(r.subscriptions, entry)
}

func (r *Relay) endFacetLocked(facet *publication, now time.Time) {
	r.meter.stop(facet.charge, now)
	delete(r.facets, facet.key)
	if r.current[facet.key.fence] == facet {
		delete(r.current, facet.key.fence)
	}
	for entry := range r.subscriptions {
		if entry.publication == facet {
			r.endSubscriptionLocked(entry, now)
		}
	}
}

func (r *Relay) carried(fence sfu.ResourceFence, connectionID string) *publication {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.facets[facetKey{fence: fence, connectionID: connectionID}]
}

func (r *Relay) Subscribed(fence sfu.SubscriptionFence, connectionID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.subscriptionLocked(fence, connectionID) != nil
}

// HasPublication is true for an Agora facet once its Host has published.
func (r *Relay) HasPublication(fence sfu.ResourceFence, connectionID string) bool {
	r.mu.Lock()
	facet := r.facets[facetKey{fence: fence, connectionID: connectionID}]
	ready := facet != nil && facet.ready
	r.mu.Unlock()
	if facet != nil {
		return ready
	}
	return r.inner.HasPublication(fence, connectionID)
}

// PreparePublication records that the Host has published to Agora.
func (r *Relay) PreparePublication(fence sfu.ResourceFence, connectionID string, media sfu.PublicationMedia) error {
	if carried, err := r.updateFacet(fence, connectionID, media, true); carried {
		return err
	}
	return r.inner.PreparePublication(fence, connectionID, media)
}

func (r *Relay) UpdatePublication(fence sfu.ResourceFence, connectionID string, media sfu.PublicationMedia) error {
	if carried, err := r.updateFacet(fence, connectionID, media, false); carried {
		return err
	}
	return r.inner.UpdatePublication(fence, connectionID, media)
}

func (r *Relay) updateFacet(fence sfu.ResourceFence, connectionID string, media sfu.PublicationMedia, ready bool) (bool, error) {
	r.mu.Lock()
	defer r.finishAccrual(r.accrueLocked(r.options.Now()))
	facet := r.facets[facetKey{fence: fence, connectionID: connectionID}]
	if facet == nil {
		return false, nil
	}
	pixels := 0
	for _, format := range media.Formats {
		area := int64(format.Width) * int64(format.Height)
		if area > maxPicturePixels {
			return true, ErrPictureTooLarge
		}
		pixels = max(pixels, int(area))
	}
	facet.ready = facet.ready || ready
	facet.pixels = pixels
	return true, nil
}

// PublicationDemand has no layers to report for Agora: its SDK adapts the stream.
func (r *Relay) PublicationDemand(fence sfu.ResourceFence, connectionID string) (int, error) {
	if r.carried(fence, connectionID) != nil {
		return 0, errNoWebRTC
	}
	return r.inner.PublicationDemand(fence, connectionID)
}

func (r *Relay) AcceptPublisherOffer(fence sfu.ResourceFence, connectionID string, offer webrtc.SessionDescription) (webrtc.SessionDescription, error) {
	if r.carried(fence, connectionID) != nil {
		return webrtc.SessionDescription{}, errNoWebRTC
	}
	return r.inner.AcceptPublisherOffer(fence, connectionID, offer)
}

func (r *Relay) AddPublisherICE(fence sfu.ResourceFence, connectionID string, candidate webrtc.ICECandidateInit) error {
	if r.carried(fence, connectionID) != nil {
		return errNoWebRTC
	}
	return r.inner.AddPublisherICE(fence, connectionID, candidate)
}

// PrepareSubscriber returns an empty description for an Agora subscription:
// its Viewer joins the channel from sfu-config and needs no server offer.
func (r *Relay) PrepareSubscriber(ctx context.Context, fence sfu.SubscriptionFence, connectionID string) (webrtc.SessionDescription, error) {
	if r.Subscribed(fence, connectionID) {
		return webrtc.SessionDescription{}, nil
	}
	return r.inner.PrepareSubscriber(ctx, fence, connectionID)
}

func (r *Relay) ApplySubscriberAnswer(fence sfu.SubscriptionFence, connectionID string, answer webrtc.SessionDescription) error {
	if r.Subscribed(fence, connectionID) {
		return errNoWebRTC
	}
	return r.inner.ApplySubscriberAnswer(fence, connectionID, answer)
}

func (r *Relay) AddSubscriberICE(fence sfu.SubscriptionFence, connectionID string, candidate webrtc.ICECandidateInit) error {
	if r.Subscribed(fence, connectionID) {
		return errNoWebRTC
	}
	return r.inner.AddSubscriberICE(fence, connectionID, candidate)
}

func (r *Relay) RestartSubscriber(fence sfu.SubscriptionFence, connectionID string) (webrtc.SessionDescription, error) {
	if r.Subscribed(fence, connectionID) {
		return webrtc.SessionDescription{}, errNoWebRTC
	}
	return r.inner.RestartSubscriber(fence, connectionID)
}

// CloseSubscription ends the named picture connection, or every picture
// connection of the Viewer's room edge when connectionID names that edge.
func (r *Relay) CloseSubscription(fence sfu.SubscriptionFence, connectionID string) error {
	r.RetireSubscription(fence, connectionID)
	return r.inner.CloseSubscription(fence, connectionID)
}

// RetireSubscription drops Agora credentials without closing a room voice edge.
func (r *Relay) RetireSubscription(fence sfu.SubscriptionFence, connectionID string) {
	r.mu.Lock()
	now := r.options.Now()
	spent := r.accrueLocked(now)
	retired := false
	for entry := range r.subscriptions {
		if entry.publication.key.fence == fence.ResourceFence && entry.viewerPeerID == fence.ViewerPeerID &&
			(entry.connectionID == connectionID || entry.logicalConnectionID == connectionID) {
			r.endSubscriptionLocked(entry, now)
			retired = true
		}
	}
	if retired && !spent {
		r.saveLocked(now)
	}
	r.finishAccrual(spent)
}

func (r *Relay) ClosePublication(fence sfu.ResourceFence) error {
	r.DetachPublication(fence)
	return r.inner.ClosePublication(fence)
}

// DetachPublication retires all Agora facets under a draining publication
// fence. The embedded runtime's physical drain can finish independently.
func (r *Relay) DetachPublication(fence sfu.ResourceFence) {
	r.mu.Lock()
	now := r.options.Now()
	spent := r.accrueLocked(now)
	retired := false
	for key, facet := range r.facets {
		if key.fence == fence {
			r.endFacetLocked(facet, now)
			retired = true
		}
	}
	if retired && !spent {
		r.saveLocked(now)
	}
	r.finishAccrual(spent)
}

// RetirePublication detaches one picture facet and keeps the room reservation.
func (r *Relay) RetirePublication(fence sfu.ResourceFence, connectionID string) func() error {
	r.mu.Lock()
	now := r.options.Now()
	spent := r.accrueLocked(now)
	facet := r.facets[facetKey{fence: fence, connectionID: connectionID}]
	if facet != nil {
		r.endFacetLocked(facet, now)
		if !spent {
			r.saveLocked(now)
		}
	}
	r.finishAccrual(spent)
	if facet != nil {
		return nil
	}
	return r.inner.RetirePublication(fence, connectionID)
}

func (r *Relay) ConfigureVoice(plan sfu.VoiceConnectionPlan, events func(sfu.VoiceMediaEvent)) (func() error, error) {
	return r.inner.ConfigureVoice(plan, events)
}

func (r *Relay) SignalVoice(room, peer, session, connection string, signal sfu.VoiceSignal) error {
	return r.inner.SignalVoice(room, peer, session, connection, signal)
}

func (r *Relay) CloseVoice(room, peer, session, connection string) func() error {
	return r.inner.CloseVoice(room, peer, session, connection)
}

func randomBytes(size int) []byte {
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		panic(err)
	}
	return value
}

func randomHex(size int) string {
	return hex.EncodeToString(randomBytes(size))
}

// randomUID returns a nonzero Agora uid distinct from avoid.
func randomUID(avoid uint32) uint32 {
	for {
		if uid := binary.LittleEndian.Uint32(randomBytes(4)); uid != 0 && uid != avoid {
			return uid
		}
	}
}

func errorType(err error) string {
	return fmt.Sprintf("%T", err)
}
