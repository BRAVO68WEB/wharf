package analytics

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// flushEvery is how often a quiet registry still persists counters.
	flushEvery = 2 * time.Second
	// flushBatch starts a flush early once this many events are waiting,
	// so a burst of pulls does not sit in memory until the ticker.
	flushBatch = 256
	// flushTimeout bounds the final flush during process shutdown.
	flushTimeout = 10 * time.Second
)

// Batcher buffers pull and egress events in memory and writes them on a
// background goroutine. Record never touches SQLite. Close flushes what
// remains and waits for that write.
type Batcher struct {
	sqlDB *sql.DB
	every time.Duration
	limit int

	mu      sync.Mutex
	pending []Event
	apply   func(context.Context, []Event) error

	kick chan struct{}
	stop chan struct{}
	done chan struct{}

	startOnce sync.Once
	closeOnce sync.Once
	started   atomic.Bool
	closeErr  error
}

// NewBatcher returns a batcher that flushes every two seconds and whenever
// 256 events are waiting. Call Start before serving, and Close after the
// HTTP server has drained.
func NewBatcher(sqlDB *sql.DB) *Batcher {
	b := &Batcher{
		sqlDB: sqlDB,
		every: flushEvery,
		limit: flushBatch,
		kick:  make(chan struct{}, 1),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	b.apply = b.defaultApply
	return b
}

func (b *Batcher) defaultApply(ctx context.Context, events []Event) error {
	_, err := Apply(ctx, b.sqlDB, events, false)
	return err
}

// Start launches the flush loop. A second call does nothing.
func (b *Batcher) Start() {
	if b == nil {
		return
	}
	b.startOnce.Do(func() {
		b.started.Store(true)
		go b.loop()
	})
}

// Record appends one event. It does not wait for SQLite. A full batch
// wakes the flush loop without blocking the caller when a wake is already
// pending.
func (b *Batcher) Record(ev Event) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.pending = append(b.pending, ev)
	n := len(b.pending)
	b.mu.Unlock()
	if n < b.limit {
		return
	}
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

// Flush writes the events buffered so far. Concurrent Record calls append
// to a fresh slice and are not included in this write.
func (b *Batcher) Flush(ctx context.Context) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	pending := b.pending
	b.pending = nil
	b.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	apply := b.apply
	if apply == nil {
		apply = b.defaultApply
	}
	if err := apply(ctx, pending); err != nil {
		b.mu.Lock()
		b.pending = append(pending, b.pending...)
		b.mu.Unlock()
		return err
	}
	return nil
}

// Close stops the flush loop and writes whatever is left. It is safe to
// call more than once. When Start was never called, Close flushes on the
// caller.
func (b *Batcher) Close() error {
	if b == nil {
		return nil
	}
	b.closeOnce.Do(func() {
		if !b.started.Load() {
			ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
			defer cancel()
			b.closeErr = b.Flush(ctx)
			return
		}
		close(b.stop)
		<-b.done
	})
	return b.closeErr
}

func (b *Batcher) loop() {
	defer close(b.done)
	ticker := time.NewTicker(b.every)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := b.Flush(context.Background()); err != nil {
				slog.Error("analytics flush", "err", err)
			}
		case <-b.kick:
			if err := b.Flush(context.Background()); err != nil {
				slog.Error("analytics flush", "err", err)
			}
		case <-b.stop:
			ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
			b.closeErr = b.Flush(ctx)
			cancel()
			return
		}
	}
}
