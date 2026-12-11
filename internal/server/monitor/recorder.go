package monitor

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TNTcraftHIM/Piik/internal/diagnostics"
)

const (
	queueCapacity = 1024
	batchSize     = 32
	flushInterval = 2 * time.Second
	pruneInterval = 24 * time.Hour
)

type Options struct {
	DatabasePath  string
	RetentionDays int
	// Now returns Unix milliseconds. Only the writer calls it.
	Now    func() int64
	Logger *slog.Logger
}

// Recorder owns the queue and its single SQLite writer.
type Recorder struct {
	queue   chan Event
	dropped atomic.Int64
	invalid atomic.Int64
	logger  *slog.Logger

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
	r := &Recorder{
		queue:  make(chan Event, queueCapacity),
		done:   make(chan struct{}),
		logger: options.Logger,
	}
	go r.run(store, options.Now, options.RetentionDays)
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

func (r *Recorder) run(store *store, now func() int64, retentionDays int) {
	defer close(r.done)
	flushTicker := time.NewTicker(flushInterval)
	defer flushTicker.Stop()
	pruneTicker := time.NewTicker(pruneInterval)
	defer pruneTicker.Stop()
	prune := func() {
		if err := store.prune(now(), retentionDays); err != nil {
			r.logger.Warn("Monitor could not prune old data", diagnostics.Error(err))
		}
	}
	prune()
	batch := make([]Event, 0, batchSize)
	flush := func() error {
		if invalid := r.invalid.Swap(0); invalid > 0 {
			r.logger.Warn("Monitor rejected invalid events", "count", invalid)
		}
		dropped := r.dropped.Swap(0)
		if len(batch) == 0 && dropped == 0 {
			return nil
		}
		err := store.write(batch, dropped, now())
		clear(batch)
		batch = batch[:0]
		if err != nil {
			r.dropped.Add(dropped)
			r.logger.Warn("Monitor could not write events", diagnostics.Error(err))
		}
		return err
	}
	for {
		select {
		case event, ok := <-r.queue:
			if !ok {
				r.closeErr = errors.Join(flush(), store.db.Close())
				return
			}
			batch = append(batch, event)
			if len(batch) == batchSize {
				_ = flush()
			}
		case <-flushTicker.C:
			_ = flush()
		case <-pruneTicker.C:
			prune()
		}
	}
}

// Close stops accepting events and waits for the writer to drain and close.
// A caller's deadline bounds its wait, leaving the same drain running.
func (r *Recorder) Close(ctx context.Context) error {
	r.gate.Lock()
	if !r.closed {
		r.closed = true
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
