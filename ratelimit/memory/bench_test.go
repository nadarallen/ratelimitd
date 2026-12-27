package memory

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

var sinkMemDec ratelimit.Decision

func BenchmarkMemory(b *testing.B) {
	const numKeys = 10_000
	keys := make([]string, numKeys)
	for i := range keys {
		keys[i] = fmt.Sprintf("bench-key-%d", i)
	}
	singleKey := "bench-single-key"

	algs := []struct {
		name string
		lim  ratelimit.Limit
	}{
		{
			name: "token_bucket",
			lim: ratelimit.Limit{
				Algorithm: ratelimit.TokenBucket,
				Rate:      1_000_000_000,
				Period:    time.Second,
				Burst:     1_000_000_000,
			},
		},
		{
			name: "gcra",
			lim: ratelimit.Limit{
				Algorithm: ratelimit.GCRA,
				Rate:      1_000_000,
				Period:    time.Second,
				Burst:     1_000_000,
			},
		},
		{
			name: "sliding_window_log",
			// Sliding-window log state size grows with the limit, so fix the limit at 100.
			lim: ratelimit.Limit{
				Algorithm: ratelimit.SlidingWindow,
				Rate:      100,
				Period:    time.Second,
			},
		},
	}

	ctx := context.Background()

	for _, alg := range algs {
		b.Run(alg.name, func(b *testing.B) {
			b.Run("single_key", func(b *testing.B) {
				b.ReportAllocs()
				store := New(Options{SweepInterval: -1})
				b.Cleanup(func() { _ = store.Close() })

				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					var dec ratelimit.Decision
					for pb.Next() {
						d, err := store.Allow(ctx, singleKey, alg.lim, 1)
						if err != nil {
							b.Fatal(err)
						}
						dec = d
					}
					sinkMemDec = dec
				})
			})

			b.Run("many_keys", func(b *testing.B) {
				b.ReportAllocs()
				store := New(Options{SweepInterval: -1})
				b.Cleanup(func() { _ = store.Close() })

				var goroutineSeq atomic.Uint64
				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					// Give each goroutine its own starting offset to avoid atomic contention in the hot loop.
					idx := int((goroutineSeq.Add(1) - 1) * 997 % uint64(len(keys))) //nolint:gosec // bounded by len(keys)
					var dec ratelimit.Decision
					for pb.Next() {
						d, err := store.Allow(ctx, keys[idx], alg.lim, 1)
						if err != nil {
							b.Fatal(err)
						}
						dec = d
						idx++
						if idx == len(keys) {
							idx = 0
						}
					}
					sinkMemDec = dec
				})
			})
		})
	}
}
