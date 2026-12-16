package redisstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/nadarallen/ratelimitd/clock"
	"github.com/nadarallen/ratelimitd/ratelimit"
)

func newTestClient(t *testing.T, addr string) *redis.Client {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{
		Addr:        addr,
		DialTimeout: 500 * time.Millisecond,
		ReadTimeout: 500 * time.Millisecond,
	})
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func TestNewRequiresClient(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("New(Options{}) = nil error, want non-nil")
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
