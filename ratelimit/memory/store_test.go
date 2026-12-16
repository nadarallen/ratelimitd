package memory

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/clock"
	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/nadarallen/ratelimitd/ratelimit/ratelimittest"
)

func TestMemoryConformance(t *testing.T) {
	factory := func(t *testing.T, clk *clock.Fake) ratelimit.Limiter {
		t.Helper()
		return New(Options{Clock: clk, SweepInterval: -1})
	}
	ratelimittest.Run(t, factory, ratelimittest.Options{})
}

func TestMemoryConcurrentSingleKey(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	store := New(Options{Clock: clk, SweepInterval: -1})
	t.Cleanup(func() { _ = store.Close() })

	lim := ratelimit.Limit{
		Algorithm: ratelimit.GCRA,
		Rate:      50,
		Period:    time.Second,
		Burst:     50,
	}

	const goroutines = 200
	var allowed atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})

	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			dec, err := store.Allow(context.Background(), "shared-key", lim, 1)
			if err != nil {
				t.Errorf("Allow() unexpected error: %v", err)
				return
			}
			if dec.Allowed {
				allowed.Add(1)
			}
		}()
	}

	close(start)
	wg.Wait()

	if got := allowed.Load(); got != 50 {
		t.Fatalf("allowed = %d, want 50", got)
	}
}

func TestMemoryConcurrentManyKeys(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	store := New(Options{Clock: clk, Shards: 16, SweepInterval: -1})
	t.Cleanup(func() { _ = store.Close() })

	const numKeys = 64
	const perKeyGoroutines = 50
	const burst = 10
	lim := ratelimit.Limit{
		Algorithm: ratelimit.TokenBucket,
		Rate:      10,
		Period:    time.Second,
		Burst:     burst,
	}

	counts := make([]atomic.Int64, numKeys)
	var wg sync.WaitGroup
	start := make(chan struct{})

	for k := range numKeys {
		key := fmt.Sprintf("key-%d", k)
		for range perKeyGoroutines {
			wg.Add(1)
			go func(idx int, kStr string) {
				defer wg.Done()
				<-start
				dec, err := store.Allow(context.Background(), kStr, lim, 1)
				if err != nil {
					t.Errorf("Allow(%s) unexpected error: %v", kStr, err)
					return
				}
				if dec.Allowed {
					counts[idx].Add(1)
				}
			}(k, key)
		}
	}

	close(start)
	wg.Wait()

	for k := range numKeys {
		if got := counts[k].Load(); got != burst {
			t.Fatalf("key-%d allowed = %d, want %d", k, got, burst)
		}
	}
}

func TestMemorySweepRemovesExpired(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	store := New(Options{Clock: clk, SweepInterval: -1})
	t.Cleanup(func() { _ = store.Close() })

	lim := ratelimit.Limit{
		Algorithm: ratelimit.GCRA,
		Rate:      10,
		Period:    time.Second,
		Burst:     2,
	}

	for i := range 10 {
		_, err := store.Allow(context.Background(), fmt.Sprintf("k-%d", i), lim, 1)
		if err != nil {
			t.Fatalf("Allow() error: %v", err)
		}
	}
	if store.Len() != 10 {
		t.Fatalf("Len() = %d, want 10", store.Len())
	}

	// TTL for 10/s cost 1 is 100ms + 1ms grace = 101ms.
	clk.Advance(200 * time.Millisecond)

	if removed := store.Sweep(); removed != 10 {
		t.Fatalf("Sweep() = %d, want 10", removed)
	}
	if store.Len() != 0 {
		t.Fatalf("Len() after Sweep = %d, want 0", store.Len())
	}
}

func TestMemoryMaxKeys(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	// Shards: 1 ensures all keys map to the same shard so sweep-on-insert sees them.
	store := New(Options{Clock: clk, Shards: 1, MaxKeys: 2, SweepInterval: -1})
	t.Cleanup(func() { _ = store.Close() })

	lim := ratelimit.Limit{
		Algorithm: ratelimit.GCRA,
		Rate:      10,
		Period:    time.Second,
		Burst:     2,
	}

	ctx := context.Background()
	if _, err := store.Allow(ctx, "k1", lim, 1); err != nil {
		t.Fatalf("k1 Allow() error: %v", err)
	}
	if _, err := store.Allow(ctx, "k2", lim, 1); err != nil {
		t.Fatalf("k2 Allow() error: %v", err)
	}

	if _, err := store.Allow(ctx, "k3", lim, 1); !errors.Is(err, ratelimit.ErrCapacity) {
		t.Fatalf("k3 Allow() error = %v, want ErrCapacity", err)
	}

	// Advance past TTL of k1/k2 (101ms); inserting k3 sweeps shard and succeeds.
	clk.Advance(200 * time.Millisecond)
	dec, err := store.Allow(ctx, "k3", lim, 1)
	if err != nil {
		t.Fatalf("k3 Allow() after expiry error: %v", err)
	}
	if !dec.Allowed {
		t.Fatal("k3 should be allowed after expiry")
	}
}

func TestMemoryCloseIsIdempotent(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	store := New(Options{Clock: clk, SweepInterval: time.Minute})

	if err := store.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}

	lim := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 2}
	if _, err := store.Allow(context.Background(), "k1", lim, 1); !errors.Is(err, ratelimit.ErrBackend) {
		t.Fatalf("Allow() after Close() error = %v, want ErrBackend", err)
	}
}

func TestMemoryDefaultOptions(t *testing.T) {
	s := New(Options{})
	t.Cleanup(func() { _ = s.Close() })

	if len(s.shards) != defaultShards {
		t.Fatalf("default shards = %d, want %d", len(s.shards), defaultShards)
	}
	if s.maxKeys != defaultMaxKeys {
		t.Fatalf("default maxKeys = %d, want %d", s.maxKeys, defaultMaxKeys)
	}
	if s.stopCh == nil {
		t.Fatal("default SweepInterval should start background janitor")
	}
}

func TestMemoryOptionsEdgeCases(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	store := New(Options{Clock: clk, Shards: 3, MaxKeys: -1, SweepInterval: -1})
	t.Cleanup(func() { _ = store.Close() })

	if len(store.shards) != 4 {
		t.Fatalf("Shards(3) rounded to %d, want 4", len(store.shards))
	}
	if store.maxKeys != 0 {
		t.Fatalf("MaxKeys(-1) = %d, want 0 (unlimited)", store.maxKeys)
	}
	if store.stopCh != nil {
		t.Fatal("SweepInterval(-1) should disable background janitor")
	}

	// Context cancellation returns ErrBackend.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	lim := ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 2}
	if _, err := store.Allow(ctx, "k1", lim, 1); !errors.Is(err, ratelimit.ErrBackend) {
		t.Fatalf("Allow() with canceled context error = %v, want ErrBackend", err)
	}

	// Invalid limit returns ErrInvalidLimit.
	badLim := ratelimit.Limit{Algorithm: "unknown", Rate: 10, Period: time.Second}
	if _, err := store.Allow(context.Background(), "k1", badLim, 1); !errors.Is(err, ratelimit.ErrInvalidLimit) {
		t.Fatalf("Allow() with invalid limit error = %v, want ErrInvalidLimit", err)
	}
}

func TestHashLimitUsesEffectiveBurst(t *testing.T) {
	a := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second}
	b := a
	b.Burst = 10 // same effective limit as Burst 0
	if ratelimit.LimitHash(a) != ratelimit.LimitHash(b) {
		t.Fatal("Burst 0 and Burst == Rate must hash identically")
	}
	b.Burst = 11
	if ratelimit.LimitHash(a) == ratelimit.LimitHash(b) {
		t.Fatal("different effective burst must hash differently")
	}
}
