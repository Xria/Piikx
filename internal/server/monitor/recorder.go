package monitor

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/diagnostics"
	"github.com/TNTcraftHIM/Piik/internal/server/config"
)

const (
	queueCapacity = 1024
	batchSize     = 32
	flushInterval = 2 * time.Second
	pruneInterval = 24 * time.Hour
)

type Options struct {
	DatabasePath    string
	RetentionDays   int
	AlertTargets    []config.MonitorAlertTarget
	AlertRelayToken string
	AlertCooldown   time.Duration
	DigestTime      *time.Duration
	HostProbe       bool
	ExternalProbe   bool
	// Now returns Unix milliseconds at startup and in the writer.
	Now    func() int64
	Logger *slog.Logger
}

// Recorder owns the queue and its single SQLite writer.
type Recorder struct {
	store          *store
	alerts         *alertService
	healthRequests chan healthRequest
	latestMu       sync.RWMutex
	latest         map[Probe]healthSample
	flushes        chan chan error
	queue          chan Event
	dropped        atomic.Int64
	invalid        atomic.Int64
	logger         *slog.Logger

	// gate serializes closing the channel against producers. Close is its
	// only writer, so a failed TryRLock means shutdown is in progress.
	gate     sync.RWMutex
	closed   bool
	done     chan struct{}
	closeErr error
}

func Open(ctx context.Context, options Options) (*Recorder, error) {
	store, err := openStore(ctx, options.DatabasePath)
	if err != nil {
		return nil, err
	}
	if options.Now == nil {
		options.Now = func() int64 { return time.Now().UnixMilli() }
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	if err := store.initHealth(ctx, options); err != nil {
		return nil, errors.Join(err, store.read.Close(), store.db.Close())
	}
	r := &Recorder{
		store:          store,
		healthRequests: make(chan healthRequest),
		latest:         make(map[Probe]healthSample),
		queue:          make(chan Event, queueCapacity),
		done:           make(chan struct{}),
		logger:         options.Logger,
	}
	if len(options.AlertTargets) > 0 {
		r.alerts = newAlertService(options)
		if options.DigestTime != nil {
			r.flushes = make(chan chan error)
			at := *options.DigestTime
			r.alerts.workers.Go(func() { r.runDigest(at) })
		}
	}
	go r.run(options)
	return r, nil
}

// Record observes an event without blocking or doing I/O in the producer.
func (r *Recorder) Record(event Event) {
	if !r.gate.TryRLock() {
		return
	}
	defer r.gate.RUnlock()
	if r.closed {
		return
	}
	if !event.valid() {
		r.invalid.Add(1)
		return
	}
	select {
	case r.queue <- event:
	default:
		r.dropped.Add(1)
	}
}

func (r *Recorder) run(options Options) {
	defer close(r.done)
	store := r.store
	now := options.Now
	var staleTicks <-chan time.Time
	if r.alerts != nil && (options.HostProbe || options.ExternalProbe) {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		staleTicks = ticker.C
	}
	flushTicker := time.NewTicker(flushInterval)
	defer flushTicker.Stop()
	pruneTicker := time.NewTicker(pruneInterval)
	defer pruneTicker.Stop()
	prune := func() {
		if err := store.prune(now(), options.RetentionDays); err != nil {
			r.logger.Warn("Monitor could not prune old data", diagnostics.Error(err))
		}
	}
	prune()
	batch := make([]Event, 0, batchSize)
	writeFailed := false
	flush := func() error {
		if invalid := r.invalid.Swap(0); invalid > 0 {
			r.logger.Warn("Monitor rejected invalid events", "count", invalid)
		}
		dropped := r.dropped.Swap(0)
		if len(batch) == 0 && dropped == 0 {
			return nil
		}
		at := now()
		quota, err := store.write(batch, dropped, at)
		if err != nil {
			r.dropped.Add(dropped + int64(len(batch)))
			r.logger.Warn("Monitor could not write events", diagnostics.Error(err))
			if !writeFailed && r.alerts != nil {
				r.alerts.send(unavailableNotification(at))
			}
		} else if r.alerts != nil {
			for _, e := range quota {
				r.alerts.send(eventNotification(e, 0))
			}
		}
		writeFailed = err != nil
		clear(batch)
		batch = batch[:0]
		return err
	}
	accept := func(event Event) {
		if r.alerts != nil {
			r.alerts.observe(event)
		}
		batch = append(batch, event)
		if len(batch) == batchSize {
			_ = flush()
		}
	}
	events := r.queue
	var deliveries <-chan deliveryWrite
	if r.alerts != nil {
		deliveries = r.alerts.results
	}
	for events != nil || deliveries != nil {
		select {
		case request := <-r.healthRequests:
			accepted, err := r.writeHealth(request.ctx, request.probe, request.body, now())
			request.done <- healthResult{accepted, err}
		case <-staleTicks:
			if err := r.checkStale(now()); err != nil {
				r.logger.Warn("Monitor could not check probe heartbeats", diagnostics.Error(err))
			}
		case event, ok := <-events:
			if !ok {
				r.closeErr = flush()
				events = nil
				continue
			}
			accept(event)
		case write, ok := <-deliveries:
			if !ok {
				deliveries = nil
				continue
			}
			if err := store.writeDelivery(write.Delivery, now()); err != nil {
				r.logger.Warn("Monitor could not write delivery result", "target", write.Target)
			}
			if write.ErrorClass != "" {
				r.logger.Warn("Monitor notification delivery failed", "target", write.Target,
					"error_class", write.ErrorClass, "attempts", write.Attempts)
			}
			close(write.done)
		case done := <-r.flushes:
			// Include events already queued for the digest, even if the next
			// periodic flush has not arrived. Later arrivals stay in the queue.
			for range len(events) {
				accept(<-events)
			}
			done <- flush()
		case <-flushTicker.C:
			_ = flush()
		case <-pruneTicker.C:
			prune()
		}
	}
	r.closeErr = errors.Join(r.closeErr, store.read.Close(), store.db.Close())
}

// StopAlerts cancels notifications while leaving the event writer available
// for shutdown observations from signaling and the Agora meter.
func (r *Recorder) StopAlerts() {
	if r.alerts != nil {
		r.alerts.stop()
	}
}

// Close stops accepting events and waits for the writer to drain and close.
// A caller's deadline bounds its wait, leaving the same drain running.
func (r *Recorder) Close(ctx context.Context) error {
	r.gate.Lock()
	if !r.closed {
		r.closed = true
		r.StopAlerts()
		close(r.queue)
	}
	r.gate.Unlock()
	select {
	case <-r.done:
		return r.closeErr
	default:
	}
	select {
	case <-r.done:
		return r.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}
