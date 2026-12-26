//go:build integration

package redisstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

var sinkRedisDec ratelimit.Decision

func BenchmarkRedis(b *testing.B) {
	ctx := context.Background()
	ctr, err := tcredis.Run(ctx, "redis:7.4-alpine")
	testcontainers.CleanupContainer(b, ctr)
	if err != nil {
		b.Fatalf("start redis container: %v", err)
	}
	connStr, err := ctr.ConnectionString(ctx)
	if err != nil {
		b.Fatalf("redis ConnectionString: %v", err)
	}

	opts, err := redis.ParseURL(connStr)
	if err != nil {
		b.Fatalf("ParseURL(%q): %v", connStr, err)
	}
	opts.ContextTimeoutEnabled = true
	opts.DialTimeout = 500 * time.Millisecond
	opts.ReadTimeout = 2 * time.Second
	rdb := redis.NewClient(opts)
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
		keys[i] = fmt.Sprintf("bench-redis-%d", i)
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

	for _, alg := range algs {
		b.Run(alg.name, func(b *testing.B) {
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				dec, err := store.Allow(ctx, keys[i%len(keys)], alg.lim, 1)
				if err != nil {
					b.Fatal(err)
				}
				sinkRedisDec = dec
				i++
			}
		})
	}
}
