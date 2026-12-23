package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/internal/config"
	"github.com/nadarallen/ratelimitd/ratelimit"
)

func testMemoryConfig() *config.Config {
	return &config.Config{
		Server: config.ServerConfig{
			HTTPAddr:        "127.0.0.1:0",
			GRPCAddr:        "127.0.0.1:0",
			ShutdownTimeout: 2 * time.Second,
		},
		Backend: config.BackendConfig{
			Type:   "memory",
			Memory: config.MemoryConfig{MaxKeys: 1000},
		},
		OnBackendError: "allow",
		LogLevel:       "info",
		Policies: []config.PolicyConfig{
			{
				Name:      "burst2",
				Algorithm: "token_bucket",
				Rate:      1,
				Period:    time.Minute,
				Burst:     2,
			},
		},
	}
}

func TestServerEndToEndMemory(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	srv, err := New(testMemoryConfig(), logger)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- srv.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-runErrCh; err != nil {
			t.Errorf("Run: %v", err)
		}
	})

	url := "http://" + srv.HTTPAddr() + "/v1/check"
	wantAllowed := []bool{true, true, false}
	for i, want := range wantAllowed {
		resp, err := http.Post(url, "application/json", strings.NewReader(`{"policy":"burst2","key":"client:1"}`))
		if err != nil {
			t.Fatalf("req %d: %v", i, err)
		}
		var body struct {
			Allowed bool `json:"allowed"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			_ = resp.Body.Close()
			t.Fatalf("decode %d: %v", i, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("req %d status = %d, want 200", i, resp.StatusCode)
		}
		if body.Allowed != want {
			t.Fatalf("req %d allowed = %v, want %v", i, body.Allowed, want)
		}
	}
}

type blockingLimiter struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (b *blockingLimiter) Allow(_ context.Context, _ string, limit ratelimit.Limit, _ int64) (ratelimit.Decision, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return ratelimit.Decision{
		Allowed:   true,
		Limit:     limit.Capacity(),
		Remaining: limit.Capacity() - 1,
	}, nil
}

func (b *blockingLimiter) Close() error { return nil }

func TestServerGracefulShutdown(t *testing.T) {
	cfg := testMemoryConfig()
	limits, err := cfg.Limits()
	if err != nil {
		t.Fatal(err)
	}

	blocker := &blockingLimiter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	srv, err := newWithLimiter(cfg, limits, logger, blocker, func(context.Context) error { return nil }, nil)
	if err != nil {
		t.Fatalf("newWithLimiter: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- srv.Run(ctx)
	}()

	type httpRes struct {
		status  int
		allowed bool
		err     error
	}
	reqDone := make(chan httpRes, 1)
	go func() {
		resp, err := http.Post("http://"+srv.HTTPAddr()+"/v1/check", "application/json", strings.NewReader(`{"policy":"burst2","key":"slow"}`))
		if err != nil {
			reqDone <- httpRes{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		var body struct {
			Allowed bool `json:"allowed"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			reqDone <- httpRes{err: err}
			return
		}
		reqDone <- httpRes{status: resp.StatusCode, allowed: body.Allowed}
	}()

	// Wait until the request is actively inside Allow, then trigger shutdown.
	<-blocker.entered
	cancel()

	select {
	case err := <-runErrCh:
		t.Fatalf("Run returned prematurely before in-flight request finished: %v", err)
	default:
	}

	close(blocker.release)

	res := <-reqDone
	if res.err != nil {
		t.Fatalf("in-flight HTTP request failed: %v", res.err)
	}
	if res.status != http.StatusOK || !res.allowed {
		t.Fatalf("in-flight HTTP response = %+v, want status=200 allowed=true", res)
	}

	if err := <-runErrCh; err != nil {
		t.Fatalf("Run returned error on shutdown: %v", err)
	}
}

func TestServerRedisUnavailableAtStartup(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	cfg := testMemoryConfig()
	cfg.Backend.Type = "redis"
	cfg.Backend.Redis = config.RedisConfig{
		Addr:      closedAddr,
		Timeout:   50 * time.Millisecond,
		KeyPrefix: "rld",
	}

	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	srv, err := New(cfg, logger)
	if err == nil {
		_ = srv.closeBackend()
		_ = srv.httpLn.Close()
		t.Fatal("expected New to fail when Redis is unavailable")
	}
}
