package analytics

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BRAVO68WEB/wharf/internal/db"
)

func TestBatcher_flushIsIdempotentAndCloseDrains(t *testing.T) {
	sqlDB, err := db.OpenAndMigrate(t.Context(), filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	q := db.New(sqlDB)
	if _, err := q.CreateRepository(t.Context(), "postgres"); err != nil {
		t.Fatal(err)
	}

	b := NewBatcher(sqlDB)
	b.every = time.Hour
	ev := Event{RequestID: "live-1", Repo: "postgres", Ref: "16", Kind: KindTag, Bytes: 20, At: time.Now().UTC()}
	b.Record(ev)
	b.Record(ev)
	if err := b.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertTotals(t, q, "postgres", 1, 1, 0, 20)

	b.Start()
	b.Record(Event{RequestID: "live-2", Repo: "postgres", Ref: "16", Kind: KindTag, Bytes: 5, At: time.Now().UTC()})
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	assertTotals(t, q, "postgres", 2, 2, 0, 25)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestBatcher_recordDoesNotWaitOnSQLite(t *testing.T) {
	b := NewBatcher(nil)
	started := make(chan struct{})
	release := make(chan struct{})
	b.apply = func(context.Context, []Event) error {
		close(started)
		<-release
		return nil
	}
	b.Record(Event{RequestID: "1", Repo: "postgres", Kind: KindTag, At: time.Now()})
	flushDone := make(chan struct{})
	go func() {
		_ = b.Flush(context.Background())
		close(flushDone)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("flush did not start")
	}

	recorded := make(chan struct{})
	go func() {
		b.Record(Event{RequestID: "2", Repo: "postgres", Kind: KindBlob, At: time.Now()})
		close(recorded)
	}()
	select {
	case <-recorded:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("Record blocked while a flush was writing")
	}
	close(release)
	select {
	case <-flushDone:
	case <-time.After(time.Second):
		t.Fatal("flush did not finish")
	}
}

func TestBatcher_failedFlushIsRetried(t *testing.T) {
	sqlDB, err := db.OpenAndMigrate(t.Context(), filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	q := db.New(sqlDB)
	if _, err := q.CreateRepository(t.Context(), "postgres"); err != nil {
		t.Fatal(err)
	}
	b := NewBatcher(sqlDB)
	var calls atomic.Int32
	b.apply = func(ctx context.Context, events []Event) error {
		if calls.Add(1) == 1 {
			return fmt.Errorf("locked")
		}
		return b.defaultApply(ctx, events)
	}
	b.Record(Event{RequestID: "retry-1", Repo: "postgres", Ref: "16", Kind: KindTag, Bytes: 8, At: time.Now().UTC()})
	if err := b.Flush(t.Context()); err == nil {
		t.Fatal("first flush succeeded, want the injected error")
	}
	if err := b.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertTotals(t, q, "postgres", 1, 1, 0, 8)
}

func TestBatcher_loopFlushesInTheBackground(t *testing.T) {
	sqlDB, err := db.OpenAndMigrate(t.Context(), filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	q := db.New(sqlDB)
	if _, err := q.CreateRepository(t.Context(), "postgres"); err != nil {
		t.Fatal(err)
	}
	b := NewBatcher(sqlDB)
	b.every = 20 * time.Millisecond
	b.Start()
	t.Cleanup(func() { _ = b.Close() })
	b.Record(Event{RequestID: "bg-1", Repo: "postgres", Ref: "16", Kind: KindTag, Bytes: 3, At: time.Now().UTC()})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		row, err := q.SumRepoAnalyticsSince(t.Context(), db.SumRepoAnalyticsSinceParams{
			RepoID: mustRepo(t, q, "postgres"),
			Since:  0,
		})
		if err == nil && row.Pulls == 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("background flush did not persist the pull")
}
