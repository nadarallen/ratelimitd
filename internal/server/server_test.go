package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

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

func doCheckRequest(ctx context.Context, addr, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/v1/check", strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	return client.Do(req)
}

func TestServerEndToEndMemory(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	srv, err := New(testMemoryConfig(), logger)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if srv.httpServer.ReadHeaderTimeout != httpReadHeaderTimeout ||
		srv.httpServer.ReadTimeout != httpReadTimeout ||
		srv.httpServer.WriteTimeout != httpWriteTimeout ||
		srv.httpServer.IdleTimeout != httpIdleTimeout {
		t.Fatalf("unexpected HTTP server timeouts: %+v", srv.httpServer)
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

	wantAllowed := []bool{true, true, false}
	for i, want := range wantAllowed {
		resp, err := doCheckRequest(ctx, srv.HTTPAddr(), `{"policy":"burst2","key":"client:1"}`)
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

	if strings.Contains(logBuf.String(), `"auth_enabled":true`) {
		t.Fatalf("startup log must not report auth_enabled:true: %s", logBuf.String())
	}
}

func TestServerRejectsAPIToken(t *testing.T) {
	cfg := testMemoryConfig()
	cfg.Server.APIToken = "x"
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))

	srv, err := New(cfg, logger)
	if err == nil {
		_ = srv.closeBackend()
		_ = srv.httpLn.Close()
		t.Fatal("expected New to reject configured API token until M5.3")
	}
	const wantMsg = "API token auth is not implemented until M5.3; unset RATELIMITD_API_TOKEN"
	if !strings.Contains(err.Error(), wantMsg) {
		t.Fatalf("err = %q, want substring %q", err.Error(), wantMsg)
	}

	// Even if constructed internally via newWithLimiter, Run must never log auth_enabled:true.
	limits, err := cfg.Limits()
	if err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	bufLogger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	noop := &blockingLimiter{entered: make(chan struct{}), release: make(chan struct{})}
	close(noop.release)
	internalSrv, err := newWithLimiter(cfg, limits, bufLogger, noop, nil, nil)
	if err != nil {
		t.Fatalf("newWithLimiter: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := internalSrv.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if strings.Contains(logBuf.String(), `"auth_enabled":true`) {
		t.Fatalf("Run logged auth_enabled:true: %s", logBuf.String())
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
		resp, err := doCheckRequest(context.Background(), srv.HTTPAddr(), `{"policy":"burst2","key":"slow"}`)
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

	// Wait until Shutdown closes the listener before releasing the blocker.
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		conn, err := net.DialTimeout("tcp", srv.HTTPAddr(), 50*time.Millisecond)
		if err != nil {
			break
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("listener stayed open after shutdown began")
		}
		time.Sleep(5 * time.Millisecond)
	}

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

	select {
	case err := <-runErrCh:
		if err != nil {
			t.Fatalf("Run returned error on shutdown: %v", err)
		}
	case <-time.After(cfg.Server.ShutdownTimeout):
		t.Fatalf("Run did not finish within shutdown timeout %s", cfg.Server.ShutdownTimeout)
	}
}

func TestServerShutdownTimeoutClosesConnections(t *testing.T) {
	cfg := testMemoryConfig()
	cfg.Server.ShutdownTimeout = 100 * time.Millisecond
	limits, err := cfg.Limits()
	if err != nil {
		t.Fatal(err)
	}

	blocker := &blockingLimiter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	t.Cleanup(func() { close(blocker.release) })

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

	reqErrCh := make(chan error, 1)
	go func() {
		resp, err := doCheckRequest(context.Background(), srv.HTTPAddr(), `{"policy":"burst2","key":"stuck"}`)
		if resp != nil {
			_ = resp.Body.Close()
		}
		reqErrCh <- err
	}()

	<-blocker.entered
	cancel()

	select {
	case err := <-runErrCh:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Run err = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not return after shutdown timeout")
	}

	select {
	case err := <-reqErrCh:
		if err == nil {
			t.Fatal("expected blocked HTTP request to fail when httpServer.Close() runs")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("blocked HTTP connection remained open after Run returned")
	}
}

func TestServerMiniredisOutage(t *testing.T) {
	tests := []struct {
		name           string
		onBackendError string
		wantStatus     int
		wantCode       string
	}{
		{
			name:           "fail-open",
			onBackendError: "allow",
			wantStatus:     http.StatusOK,
		},
		{
			name:           "fail-closed",
			onBackendError: "deny",
			wantStatus:     http.StatusServiceUnavailable,
			wantCode:       "unavailable",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			cfg := testMemoryConfig()
			cfg.Backend = config.BackendConfig{
				Type: "redis",
				Redis: config.RedisConfig{
					Addr:      mr.Addr(),
					Timeout:   50 * time.Millisecond,
					KeyPrefix: "rld",
				},
			}
			cfg.OnBackendError = tc.onBackendError

			logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
			srv, err := New(cfg, logger)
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

			// Healthy check before outage.
			resp, err := doCheckRequest(ctx, srv.HTTPAddr(), `{"policy":"burst2","key":"u1"}`)
			if err != nil {
				t.Fatalf("healthy check: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("healthy status = %d, want 200", resp.StatusCode)
			}

			// Simulate Redis outage.
			mr.Close()

			readyReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+srv.HTTPAddr()+"/readyz", nil)
			if err != nil {
				t.Fatal(err)
			}
			readyClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
			readyResp, err := readyClient.Do(readyReq)
			if err != nil {
				t.Fatalf("readyz: %v", err)
			}
			_ = readyResp.Body.Close()
			if readyResp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("readyz during outage = %d, want 503", readyResp.StatusCode)
			}

			outageResp, err := doCheckRequest(ctx, srv.HTTPAddr(), `{"policy":"burst2","key":"u1"}`)
			if err != nil {
				t.Fatalf("outage check: %v", err)
			}
			defer func() { _ = outageResp.Body.Close() }()
			if outageResp.StatusCode != tc.wantStatus {
				t.Fatalf("outage status = %d, want %d", outageResp.StatusCode, tc.wantStatus)
			}
			if tc.onBackendError == "allow" {
				var body struct {
					Allowed   bool  `json:"allowed"`
					Degraded  bool  `json:"degraded"`
					Remaining int64 `json:"remaining"`
				}
				if err := json.NewDecoder(outageResp.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				if !body.Allowed || !body.Degraded || body.Remaining != -1 {
					t.Fatalf("degraded body = %+v, want allowed=true degraded=true remaining=-1", body)
				}
			} else {
				var eb struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				if err := json.NewDecoder(outageResp.Body).Decode(&eb); err != nil {
					t.Fatal(err)
				}
				if eb.Error.Code != tc.wantCode {
					t.Fatalf("error.code = %q, want %q", eb.Error.Code, tc.wantCode)
				}
			}
		})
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
