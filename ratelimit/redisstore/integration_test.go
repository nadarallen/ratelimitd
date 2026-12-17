//go:build integration

package redisstore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"

	"github.com/nadarallen/ratelimitd/clock"
	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/nadarallen/ratelimitd/ratelimit/ratelimittest"
)

func startRedisContainer(t *testing.T) (*tcredis.RedisContainer, string) {
	t.Helper()
	ctx := context.Background()
	ctr, err := tcredis.Run(ctx, "redis:7.4-alpine")
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start redis container: %v", err)
	}
	connStr, err := ctr.ConnectionString(ctx)
	if err != nil {
		t.Fatalf("redis ConnectionString: %v", err)
	}
	return ctr, connStr
}

func newIntegrationClient(t *testing.T, connStr string) *redis.Client {
	t.Helper()
	opts, err := redis.ParseURL(connStr)
	if err != nil {
		t.Fatalf("ParseURL(%q): %v", connStr, err)
	}
	opts.ContextTimeoutEnabled = true
	opts.DialTimeout = 500 * time.Millisecond
	opts.ReadTimeout = 2 * time.Second
	rdb := redis.NewClient(opts)
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func TestIntegrationConformance(t *testing.T) {
	_, connStr := startRedisContainer(t)
	rdb := newIntegrationClient(t, connStr)

	var seq atomic.Int64
	factory := func(t *testing.T, clk *clock.Fake) ratelimit.Limiter {
		t.Helper()
		prefix := fmt.Sprintf("it-%d", seq.Add(1))
		store, err := New(Options{
			Client:    rdb,
			KeyPrefix: prefix,
			Timeout:   time.Second,
			Clock:     clk,
		})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		return store
	}

	ratelimittest.Run(t, factory, ratelimittest.Options{SkipTTL: true})
}

func TestIntegrationNoScriptRecovery(t *testing.T) {
	_, connStr := startRedisContainer(t)
	rdb := newIntegrationClient(t, connStr)
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	store, err := New(Options{
		Client:  rdb,
		Timeout: time.Second,
		Clock:   clk,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	if err := rdb.ScriptFlush(ctx).Err(); err != nil {
		t.Fatalf("ScriptFlush() error = %v", err)
	}

	limits := []ratelimit.Limit{
		{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 3},
		{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 3},
		{Algorithm: ratelimit.SlidingWindow, Rate: 3, Period: time.Second},
	}
	for _, lim := range limits {
		dec, err := store.Allow(ctx, "noscript-key", lim, 1)
		if err != nil {
			t.Fatalf("Allow(%s) after SCRIPT FLUSH error = %v", lim.Algorithm, err)
		}
		if !dec.Allowed || dec.Remaining != 2 {
			t.Fatalf("Allow(%s) = %+v, want allowed with remaining 2", lim.Algorithm, dec)
		}
	}
}

func TestIntegrationTwoStoresShareLimit(t *testing.T) {
	_, connStr := startRedisContainer(t)
	rdb1 := newIntegrationClient(t, connStr)
	rdb2 := newIntegrationClient(t, connStr)
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	store1, err := New(Options{Client: rdb1, Timeout: 2 * time.Second, Clock: clk})
	if err != nil {
		t.Fatalf("New(store1) error = %v", err)
	}
	t.Cleanup(func() { _ = store1.Close() })

	store2, err := New(Options{Client: rdb2, Timeout: 2 * time.Second, Clock: clk})
	if err != nil {
		t.Fatalf("New(store2) error = %v", err)
	}
	t.Cleanup(func() { _ = store2.Close() })

	const burst = 30
	const perStore = 100
	lim := ratelimit.Limit{
		Algorithm: ratelimit.GCRA,
		Rate:      burst,
		Period:    time.Second,
		Burst:     burst,
	}

	var allowed atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})

	launch := func(s *Store) {
		for range perStore {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				dec, err := s.Allow(context.Background(), "shared-key", lim, 1)
				if err != nil {
					t.Errorf("Allow() error = %v", err)
					return
				}
				if dec.Allowed {
					allowed.Add(1)
				}
			}()
		}
	}

	launch(store1)
	launch(store2)
	close(start)
	wg.Wait()

	if got := allowed.Load(); got != burst {
		t.Fatalf("jointly allowed = %d, want %d", got, burst)
	}
}

func TestIntegrationRedisDown(t *testing.T) {
	ctr, connStr := startRedisContainer(t)
	rdb := newIntegrationClient(t, connStr)

	const timeout = 100 * time.Millisecond
	store, err := New(Options{
		Client:  rdb,
		Timeout: timeout,
		Clock:   clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	stopTimeout := 2 * time.Second
	if err := ctr.Stop(context.Background(), &stopTimeout); err != nil {
		t.Fatalf("ctr.Stop() error = %v", err)
	}

	lim := ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 2}
	start := time.Now()
	_, err = store.Allow(context.Background(), "down-key", lim, 1)
	elapsed := time.Since(start)

	if !errors.Is(err, ratelimit.ErrBackend) {
		t.Fatalf("Allow() after stop error = %v, want errors.Is(ErrBackend)", err)
	}
	if elapsed > timeout+100*time.Millisecond {
		t.Fatalf("Allow() took %s, want <= %s", elapsed, timeout+100*time.Millisecond)
	}
}
