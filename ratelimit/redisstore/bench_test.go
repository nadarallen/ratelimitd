package redisstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

var sinkMiniDec ratelimit.Decision

func BenchmarkMiniredis(b *testing.B) {
	mr := miniredis.RunT(b)
	rdb := redis.NewClient(&redis.Options{
		Addr:                  mr.Addr(),
		ContextTimeoutEnabled: true,
	})
	b.Cleanup(func() { _ = rdb.Close() })

	store, err := New(Options{
		Client:  rdb,
		Timeout: time.Second,
	})
	if err != nil {
		b.Fatalf("New() error = %v", err)
	}
	b.Cleanup(func() { _ = store.Close() })

	const numKeys = 10_000
	keys := make([]string, numKeys)
	for i := range keys {
		keys[i] = fmt.Sprintf("bench-mini-%d", i)
	}

	algs := []struct {
		name string
		lim  ratelimit.Limit
	}{
		{
			name: "token_bucket",
			lim: ratelimit.Limit{
				Algorithm: ratelimit.TokenBucket,
				Rate:      1_000_000,
				Period:    time.Second,
				Burst:     1_000_000,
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
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				dec, err := store.Allow(ctx, keys[i%len(keys)], alg.lim, 1)
				if err != nil {
					b.Fatal(err)
				}
				sinkMiniDec = dec
				i++
			}
		})
	}
}
