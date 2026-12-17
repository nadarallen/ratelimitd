package redisstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/nadarallen/ratelimitd/clock"
	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/nadarallen/ratelimitd/ratelimit/memory"
	"github.com/nadarallen/ratelimitd/ratelimit/ratelimittest"
)

func newTestClient(t *testing.T, addr string) *redis.Client {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{
		Addr:                  addr,
		DialTimeout:           500 * time.Millisecond,
		ReadTimeout:           500 * time.Millisecond,
		ContextTimeoutEnabled: true,
	})
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func TestNewRequiresClient(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("New(Options{}) = nil error, want non-nil")
	}
}

func TestNewRequiresContextTimeoutEnabled(t *testing.T) {
	mr := miniredis.RunT(t)

	single := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = single.Close() })

	cluster := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{mr.Addr()}})
	t.Cleanup(func() { _ = cluster.Close() })

	ring := redis.NewRing(&redis.RingOptions{Addrs: map[string]string{"s1": mr.Addr()}})
	t.Cleanup(func() { _ = ring.Close() })

	cases := []struct {
		name   string
		client redis.UniversalClient
	}{
		{name: "client", client: single},
		{name: "cluster_client", client: cluster},
		{name: "ring", client: ring},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(Options{Client: tc.client}); err == nil {
				t.Fatalf("New() with %s without ContextTimeoutEnabled = nil error, want error", tc.name)
			}
		})
	}
}

func TestNewLoadsScripts(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := newTestClient(t, mr.Addr())

	store, err := New(Options{Client: rdb})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	shas := []string{
		store.scripts.tokenBucket.Hash(),
		store.scripts.gcra.Hash(),
		store.scripts.slidingLog.Hash(),
	}
	exists, err := rdb.ScriptExists(context.Background(), shas...).Result()
	if err != nil {
		t.Fatalf("ScriptExists() error = %v", err)
	}
	if len(exists) != len(shas) {
		t.Fatalf("ScriptExists() len = %d, want %d", len(exists), len(shas))
	}
	for i, ok := range exists {
		if !ok {
			t.Fatalf("script %d (sha=%s) not loaded in Redis", i, shas[i])
		}
	}

	if err := store.Ping(context.Background()); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
}

func TestKeyLayout(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := newTestClient(t, mr.Addr())

	store, err := New(Options{
		Client:    rdb,
		KeyPrefix: "testpfx",
		Clock:     clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	tests := []struct {
		name  string
		limit ratelimit.Limit
		tag   string
		key   string
	}{
		{
			name:  "token bucket",
			limit: ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 5},
			tag:   "tb",
			key:   "api:user:42",
		},
		{
			name:  "gcra",
			limit: ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 5},
			tag:   "gcra",
			key:   "api:user:42",
		},
		{
			name:  "sliding window log",
			limit: ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 10, Period: time.Second},
			tag:   "swl",
			key:   "api:user:42",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lh := fmt.Sprintf("%016x", ratelimit.LimitHash(tc.limit))[:8]
			want := fmt.Sprintf("testpfx:v1:%s:%s:%s", tc.tag, lh, tc.key)
			got, _, err := store.targetFor(tc.limit, tc.key)
			if err != nil {
				t.Fatalf("targetFor() error = %v", err)
			}
			if got != want {
				t.Fatalf("key = %q, want %q", got, want)
			}
		})
	}
}

func TestBackendErrorIsWrapped(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := newTestClient(t, mr.Addr())

	store, err := New(Options{Client: rdb, Timeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	mr.Close()

	lim := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 2}
	if _, err := store.Allow(context.Background(), "k1", lim, 1); !errors.Is(err, ratelimit.ErrBackend) {
		t.Fatalf("Allow() error = %v, want errors.Is(ErrBackend)", err)
	}
	if err := store.Ping(context.Background()); !errors.Is(err, ratelimit.ErrBackend) {
		t.Fatalf("Ping() error = %v, want errors.Is(ErrBackend)", err)
	}
}

func TestTimeout(t *testing.T) {
	mr := miniredis.RunT(t)

	// Start a proxy in front of miniredis that forwards during New() (SCRIPT LOAD)
	// and then stalls all client traffic to simulate an unresponsive Redis.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var stall atomic.Bool
	done := make(chan struct{})
	var wg sync.WaitGroup
	t.Cleanup(func() {
		close(done)
		_ = ln.Close()
		wg.Wait()
	})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			clientConn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(cc net.Conn) {
				defer wg.Done()
				defer func() { _ = cc.Close() }()
				upstream, err := net.Dial("tcp", mr.Addr())
				if err != nil {
					return
				}
				defer func() { _ = upstream.Close() }()

				go func() {
					<-done
					_ = cc.Close()
					_ = upstream.Close()
				}()

				var copyWG sync.WaitGroup
				copyWG.Add(2)
				go func() {
					defer copyWG.Done()
					buf := make([]byte, 4096)
					for {
						n, rerr := cc.Read(buf)
						if n > 0 {
							if stall.Load() {
								<-done
								return
							}
							if _, werr := upstream.Write(buf[:n]); werr != nil {
								return
							}
						}
						if rerr != nil {
							return
						}
					}
				}()
				go func() {
					defer copyWG.Done()
					_, _ = io.Copy(cc, upstream)
				}()
				copyWG.Wait()
			}(clientConn)
		}
	}()

	rdb := redis.NewClient(&redis.Options{
		Addr:                  ln.Addr().String(),
		DialTimeout:           200 * time.Millisecond,
		ReadTimeout:           2 * time.Second,
		MaxRetries:            -1,
		ContextTimeoutEnabled: true,
	})
	t.Cleanup(func() { _ = rdb.Close() })

	store, err := New(Options{Client: rdb, Timeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	stall.Store(true)

	lim := ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 2}
	start := time.Now()
	_, err = store.Allow(context.Background(), "k1", lim, 1)
	elapsed := time.Since(start)

	if !errors.Is(err, ratelimit.ErrBackend) {
		t.Fatalf("Allow() error = %v, want errors.Is(ErrBackend)", err)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("Allow() took %s, want <= 200ms", elapsed)
	}
}

func TestRedisConformance(t *testing.T) {
	var currentMR *miniredis.Miniredis
	factory := func(t *testing.T, clk *clock.Fake) ratelimit.Limiter {
		t.Helper()
		mr := miniredis.RunT(t)
		currentMR = mr
		rdb := newTestClient(t, mr.Addr())
		store, err := New(Options{Client: rdb, Clock: clk, Timeout: time.Second})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		return store
	}
	opts := ratelimittest.Options{
		AdvanceHook: func(d time.Duration) {
			currentMR.FastForward(d)
		},
	}
	ratelimittest.Run(t, factory, opts)
}

func TestRedisMatchesMemory(t *testing.T) {
	limits := []struct {
		name  string
		limit ratelimit.Limit
	}{
		{
			name:  "token_bucket",
			limit: ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 7, Period: 100 * time.Millisecond, Burst: 5},
		},
		{
			name:  "gcra",
			limit: ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 7, Period: 100 * time.Millisecond, Burst: 5},
		},
		{
			name:  "sliding_window_log",
			limit: ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 7, Period: 100 * time.Millisecond},
		},
		{
			name:  "tb_huge_rate_burst_1",
			limit: ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: (1 << 62) + 12345, Period: time.Second, Burst: 1},
		},
		{
			name:  "tb_max_period_max_reset",
			limit: ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 1, Period: ratelimit.MaxPeriod, Burst: 142},
		},
		{
			name:  "tb_7ms_rate_3_max_reset",
			limit: ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 3, Period: 7 * time.Millisecond, Burst: ratelimit.MaxResetMicros / 2334},
		},
		{
			name:  "tb_1ms_t1_max_reset",
			limit: ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 1000, Period: time.Millisecond, Burst: ratelimit.MaxResetMicros},
		},
		{
			name:  "gcra_max_period_max_reset",
			limit: ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 1, Period: ratelimit.MaxPeriod, Burst: 142},
		},
		{
			name:  "gcra_7ms_rate_3_max_reset",
			limit: ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 3, Period: 7 * time.Millisecond, Burst: ratelimit.MaxResetMicros / 2334},
		},
		{
			name:  "gcra_1ms_t1_max_reset",
			limit: ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 1000, Period: time.Millisecond, Burst: ratelimit.MaxResetMicros},
		},
		{
			name:  "gcra_prime_rate_max_period",
			limit: ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 999983, Period: ratelimit.MaxPeriod},
		},
		{
			name:  "swl_max_rate_max_period",
			limit: ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: ratelimit.MaxSlidingWindowRate, Period: ratelimit.MaxPeriod},
		},
		{
			name:  "swl_13_per_1ms",
			limit: ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 13, Period: time.Millisecond},
		},
	}

	for _, tc := range limits {
		t.Run(tc.name, func(t *testing.T) {
			clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
			mr := miniredis.RunT(t)
			rdb := newTestClient(t, mr.Addr())
			redisStore, err := New(Options{Client: rdb, Clock: clk, Timeout: 5 * time.Second})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			t.Cleanup(func() { _ = redisStore.Close() })

			memStore := memory.New(memory.Options{Clock: clk, SweepInterval: -1})
			t.Cleanup(func() { _ = memStore.Close() })

			rng := rand.New(rand.NewPCG(1, 5)) //nolint:gosec // fixed seed for deterministic equivalence
			ctx := context.Background()
			capLimit := tc.limit.Capacity()
			periodUs := tc.limit.Period.Microseconds()

			for step := range 400 {
				var advUs int64
				switch rng.IntN(10) {
				case 0, 1:
					// Same-instant burst.
					advUs = 0
				case 2, 3:
					// Sub-millisecond forward step.
					advUs = rng.Int64N(999) + 1
				case 4:
					// Small backwards clock step.
					advUs = -(rng.Int64N(999) + 1)
				case 5:
					// Large backwards clock step up to Period/2.
					advUs = -(rng.Int64N(max(int64(1), periodUs/2)) + 1)
				case 6, 7:
					// Quarter-period forward step.
					advUs = rng.Int64N(max(int64(1), periodUs/4)) + 1
				default:
					// Forward step up to one Period (20% keeps total drift well within 2^53).
					advUs = rng.Int64N(periodUs) + 1
				}

				adv := time.Duration(advUs) * time.Microsecond
				if adv > 0 {
					clk.Advance(adv)
					mr.FastForward(adv)
				} else if adv < 0 {
					clk.Set(clk.Now().Add(adv))
				}

				var cost int64
				switch rng.IntN(4) {
				case 0:
					cost = 1
				case 1:
					cost = capLimit
				default:
					cost = rng.Int64N(capLimit) + 1
				}

				memDec, err := memStore.Allow(ctx, "user:1", tc.limit, cost)
				if err != nil {
					t.Fatalf("step %d memory Allow() error = %v", step, err)
				}
				redDec, err := redisStore.Allow(ctx, "user:1", tc.limit, cost)
				if err != nil {
					t.Fatalf("step %d redis Allow() error = %v", step, err)
				}
				if redDec != memDec {
					t.Fatalf("step %d (adv=%s, cost=%d): redis=%+v != memory=%+v", step, adv, cost, redDec, memDec)
				}
			}
		})
	}
}

func TestRedisMatchesMemoryExtremeLimits(t *testing.T) {
	limits := []struct {
		name  string
		limit ratelimit.Limit
	}{
		{
			name:  "gcra_max_period_burst_142",
			limit: ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 1, Period: ratelimit.MaxPeriod, Burst: 142},
		},
		{
			name:  "gcra_1ms_max_burst",
			limit: ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 1000, Period: time.Millisecond, Burst: ratelimit.MaxResetMicros},
		},
	}

	for _, tc := range limits {
		t.Run(tc.name, func(t *testing.T) {
			clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
			mr := miniredis.RunT(t)
			rdb := newTestClient(t, mr.Addr())
			redisStore, err := New(Options{Client: rdb, Clock: clk})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			t.Cleanup(func() { _ = redisStore.Close() })

			memStore := memory.New(memory.Options{Clock: clk, SweepInterval: -1})
			t.Cleanup(func() { _ = memStore.Close() })

			ctx := context.Background()
			cost := tc.limit.EffectiveBurst()
			for i := range 2 {
				memDec, err := memStore.Allow(ctx, "extreme", tc.limit, cost)
				if err != nil {
					t.Fatalf("call %d memory Allow() error = %v", i, err)
				}
				redDec, err := redisStore.Allow(ctx, "extreme", tc.limit, cost)
				if err != nil {
					t.Fatalf("call %d redis Allow() error = %v", i, err)
				}
				if redDec != memDec {
					t.Fatalf("call %d: redis=%+v != memory=%+v", i, redDec, memDec)
				}
			}
		})
	}
}

func TestRedisConcurrentSingleKey(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	mr := miniredis.RunT(t)
	rdb := newTestClient(t, mr.Addr())

	store, err := New(Options{Client: rdb, Clock: clk, Timeout: time.Second})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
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

func TestRedisKeysHaveTTL(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	mr := miniredis.RunT(t)
	rdb := newTestClient(t, mr.Addr())

	store, err := New(Options{Client: rdb, Clock: clk})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	limits := []struct {
		name  string
		limit ratelimit.Limit
	}{
		{name: "token_bucket", limit: ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 2}},
		{name: "gcra", limit: ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 2}},
		{name: "sliding_window_log", limit: ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 2, Period: time.Second}},
	}

	for _, tc := range limits {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := store.Allow(context.Background(), "ttl-key", tc.limit, 1); err != nil {
				t.Fatalf("Allow() error = %v", err)
			}
			redisKey, _, err := store.targetFor(tc.limit, "ttl-key")
			if err != nil {
				t.Fatalf("targetFor() error = %v", err)
			}
			if !mr.Exists(redisKey) {
				t.Fatalf("key %q missing immediately after Allow()", redisKey)
			}
			if ttl := mr.TTL(redisKey); ttl <= 0 {
				t.Fatalf("TTL(%q) = %s, want > 0", redisKey, ttl)
			}
		})
	}
}

func TestRedisExpiredKeyRemoved(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	mr := miniredis.RunT(t)
	rdb := newTestClient(t, mr.Addr())

	store, err := New(Options{Client: rdb, Clock: clk})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	limits := []struct {
		name  string
		limit ratelimit.Limit
	}{
		{name: "token_bucket", limit: ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 2}},
		{name: "gcra", limit: ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 2}},
		{name: "sliding_window_log", limit: ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 2, Period: time.Second}},
	}

	for _, tc := range limits {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := store.Allow(context.Background(), "exp-key", tc.limit, 1); err != nil {
				t.Fatalf("Allow() error = %v", err)
			}
			redisKey, _, err := store.targetFor(tc.limit, "exp-key")
			if err != nil {
				t.Fatalf("targetFor() error = %v", err)
			}
			if !mr.Exists(redisKey) {
				t.Fatalf("expected key %q to exist before expiry", redisKey)
			}

			ttl := mr.TTL(redisKey)
			clk.Advance(ttl + 50*time.Millisecond)
			mr.FastForward(ttl + 50*time.Millisecond)

			if mr.Exists(redisKey) {
				t.Fatalf("expected key %q to be absent after advancing past TTL (%s)", redisKey, ttl)
			}
		})
	}
}

func TestRedisSlidingLogMembersUnique(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	mr := miniredis.RunT(t)
	rdb1 := newTestClient(t, mr.Addr())
	rdb2 := newTestClient(t, mr.Addr())

	store1, err := New(Options{Client: rdb1, Clock: clk})
	if err != nil {
		t.Fatalf("New(store1) error = %v", err)
	}
	t.Cleanup(func() { _ = store1.Close() })

	store2, err := New(Options{Client: rdb2, Clock: clk})
	if err != nil {
		t.Fatalf("New(store2) error = %v", err)
	}
	t.Cleanup(func() { _ = store2.Close() })

	lim := ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 5, Period: time.Second}
	ctx := context.Background()

	dec1, err := store1.Allow(ctx, "shared", lim, 1)
	if err != nil || !dec1.Allowed {
		t.Fatalf("store1 Allow() = (%+v, %v), want allowed", dec1, err)
	}
	dec2, err := store2.Allow(ctx, "shared", lim, 1)
	if err != nil || !dec2.Allowed {
		t.Fatalf("store2 Allow() = (%+v, %v), want allowed", dec2, err)
	}

	redisKey, _, err := store1.targetFor(lim, "shared")
	if err != nil {
		t.Fatalf("targetFor() error = %v", err)
	}
	card, err := rdb1.ZCard(ctx, redisKey).Result()
	if err != nil {
		t.Fatalf("ZCard() error = %v", err)
	}
	if card != 2 {
		t.Fatalf("ZCARD(%q) = %d, want 2 distinct members", redisKey, card)
	}

	// Same store at the exact same timestamp must also add distinct members.
	dec3, err := store1.Allow(ctx, "shared", lim, 1)
	if err != nil || !dec3.Allowed {
		t.Fatalf("store1 second Allow() = (%+v, %v), want allowed", dec3, err)
	}
	card, err = rdb1.ZCard(ctx, redisKey).Result()
	if err != nil {
		t.Fatalf("ZCard() error = %v", err)
	}
	if card != 3 {
		t.Fatalf("ZCARD(%q) = %d, want 3 distinct members", redisKey, card)
	}
}

func TestCloseDoesNotCloseClientAndRejectsAllow(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := newTestClient(t, mr.Addr())

	store, err := New(Options{Client: rdb})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}

	// Caller's client must remain usable.
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("client Ping() after store.Close() error = %v", err)
	}

	lim := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second}
	if _, err := store.Allow(context.Background(), "k1", lim, 1); !errors.Is(err, ratelimit.ErrBackend) {
		t.Fatalf("Allow() after Close() error = %v, want ErrBackend", err)
	}
	if err := store.Ping(context.Background()); !errors.Is(err, ratelimit.ErrBackend) {
		t.Fatalf("Ping() after Close() error = %v, want ErrBackend", err)
	}
}

func TestRedisEdgeCasesAndBackwardsSkew(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	mr := miniredis.RunT(t)
	rdb := newTestClient(t, mr.Addr())

	store, err := New(Options{Client: rdb, Clock: clk, Timeout: time.Second})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	mem := memory.New(memory.Options{Clock: clk, SweepInterval: -1})
	t.Cleanup(func() { _ = mem.Close() })

	// Canceled context returns ErrBackend.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	lim := ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 5}
	if _, err := store.Allow(cctx, "k1", lim, 1); !errors.Is(err, ratelimit.ErrBackend) {
		t.Fatalf("Allow() with canceled context error = %v, want ErrBackend", err)
	}

	// Nil context is accepted.
	//nolint:staticcheck // intentionally testing nil context handling
	if _, err := store.Allow(nil, "nil-ctx", lim, 1); err != nil {
		t.Fatalf("Allow(nil, ...) unexpected error: %v", err)
	}

	// Large SlidingWindow cost exercises batched ZADD (> 500 entries).
	swlLarge := ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 1500, Period: time.Second}
	dec, err := store.Allow(context.Background(), "bulk", swlLarge, 1200)
	if err != nil || !dec.Allowed || dec.Remaining != 300 {
		t.Fatalf("large SWL Allow() = (%+v, %v), want allowed with remaining 300", dec, err)
	}

	// Backwards clock skew matches memory store for TB and SlidingWindow.
	for _, alg := range []ratelimit.Limit{
		{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 5},
		{Algorithm: ratelimit.SlidingWindow, Rate: 5, Period: time.Second},
	} {
		ctx := context.Background()
		key := "skew-" + string(alg.Algorithm)
		d1, _ := store.Allow(ctx, key, alg, 3)
		m1, _ := mem.Allow(ctx, key, alg, 3)
		if d1 != m1 {
			t.Fatalf("%s step 1 mismatch: redis=%+v mem=%+v", alg.Algorithm, d1, m1)
		}

		clk.Set(clk.Now().Add(-300 * time.Millisecond))
		d2, _ := store.Allow(ctx, key, alg, 2)
		m2, _ := mem.Allow(ctx, key, alg, 2)
		if d2 != m2 {
			t.Fatalf("%s backwards step mismatch: redis=%+v mem=%+v", alg.Algorithm, d2, m2)
		}

		clk.Advance(300 * time.Millisecond)
		d3, _ := store.Allow(ctx, key, alg, 1)
		m3, _ := mem.Allow(ctx, key, alg, 1)
		if d3 != m3 {
			t.Fatalf("%s recovery step mismatch: redis=%+v mem=%+v", alg.Algorithm, d3, m3)
		}
	}
}
