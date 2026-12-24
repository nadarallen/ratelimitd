package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	ratelimitdv1 "github.com/nadarallen/ratelimitd/gen/ratelimitd/v1"
	"github.com/nadarallen/ratelimitd/internal/config"
	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/nadarallen/ratelimitd/ratelimit/memory"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	reflectionpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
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

	conn, err := grpc.NewClient(
		"passthrough:///"+srv.GRPCAddr(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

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

	grpcClient := ratelimitdv1.NewRateLimitServiceClient(conn)
	for i, want := range []bool{true, true, false} {
		resp, err := grpcClient.Check(ctx, &ratelimitdv1.CheckRequest{
			Policy: "burst2",
			Key:    "grpc-client:1",
		})
		if err != nil {
			t.Fatalf("gRPC req %d: %v", i, err)
		}
		if resp.GetAllowed() != want {
			t.Fatalf("gRPC req %d allowed = %v, want %v", i, resp.GetAllowed(), want)
		}
		if i == 2 && resp.GetRetryAfter().AsDuration() <= 0 {
			t.Fatalf("denied gRPC response retry_after = %s, want positive duration", resp.GetRetryAfter().AsDuration())
		}
	}
	healthResp, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{
		Service: ratelimitdv1.RateLimitService_ServiceDesc.ServiceName,
	})
	if err != nil {
		t.Fatalf("gRPC health Check: %v", err)
	}
	if healthResp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("gRPC health status = %s, want SERVING", healthResp.GetStatus())
	}
	_, err = grpcClient.Check(ctx, &ratelimitdv1.CheckRequest{
		Policy: "burst2",
		Key:    strings.Repeat("x", 4096),
	})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("oversized gRPC message status = %s, want %s", status.Code(err), codes.ResourceExhausted)
	}

	if strings.Contains(logBuf.String(), `"auth_enabled":true`) {
		t.Fatalf("startup log must not report auth_enabled:true: %s", logBuf.String())
	}
}

func TestServerAuthEndToEnd(t *testing.T) {
	const bearer = "auth-end-to-end-token"
	cfg := testMemoryConfig()
	cfg.Server.APIToken = bearer
	srv, err := New(cfg, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("New with API token: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	go func() { runErrCh <- srv.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-runErrCh; err != nil {
			t.Errorf("Run: %v", err)
		}
	})

	httpClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	httpRequest := func(authorization string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+srv.HTTPAddr()+"/v1/check",
			strings.NewReader(`{"policy":"burst2","key":"auth-client"}`))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		return httpClient.Do(req)
	}

	unauthorized, err := httpRequest("")
	if err != nil {
		t.Fatalf("unauthorized HTTP request: %v", err)
	}
	if unauthorized.StatusCode != http.StatusUnauthorized || unauthorized.Header.Get("WWW-Authenticate") != "Bearer" {
		_ = unauthorized.Body.Close()
		t.Fatalf("unauthorized HTTP status/header = %d/%q, want 401/Bearer",
			unauthorized.StatusCode, unauthorized.Header.Get("WWW-Authenticate"))
	}
	_ = unauthorized.Body.Close()

	authorized, err := httpRequest("Bearer " + bearer)
	if err != nil {
		t.Fatalf("authorized HTTP request: %v", err)
	}
	if authorized.StatusCode != http.StatusOK {
		_ = authorized.Body.Close()
		t.Fatalf("authorized HTTP status = %d, want 200", authorized.StatusCode)
	}
	_ = authorized.Body.Close()

	conn, err := grpc.NewClient(
		"passthrough:///"+srv.GRPCAddr(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	grpcClient := ratelimitdv1.NewRateLimitServiceClient(conn)
	checkReq := &ratelimitdv1.CheckRequest{Policy: "burst2", Key: "grpc-auth-client"}
	if _, err := grpcClient.Check(ctx, checkReq); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthorized gRPC status = %s, want %s", status.Code(err), codes.Unauthenticated)
	}
	authCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+bearer))
	if _, err := grpcClient.Check(authCtx, checkReq); err != nil {
		t.Fatalf("authorized gRPC Check: %v", err)
	}
	if _, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatalf("unauthenticated health Check: %v", err)
	}

	metricsResp, err := httpClient.Get("http://" + srv.HTTPAddr() + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	metricsBody, err := io.ReadAll(metricsResp.Body)
	_ = metricsResp.Body.Close()
	if err != nil {
		t.Fatalf("read /metrics: %v", err)
	}
	if metricsResp.StatusCode != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", metricsResp.StatusCode)
	}
	for _, want := range []string{
		`code="401",transport="http"`,
		`code="Unauthenticated",transport="grpc"`,
	} {
		if !strings.Contains(string(metricsBody), want) {
			t.Errorf("/metrics missing %q", want)
		}
	}
}

func TestStartupWarnsWhenAuthIsDisabled(t *testing.T) {
	tests := []struct {
		name        string
		apiValue    string
		wantWarning bool
	}{
		{name: "empty API token", wantWarning: true},
		{name: "configured API token", apiValue: "startup-auth-value"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testMemoryConfig()
			cfg.Server.APIToken = tt.apiValue
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
			srv, err := New(cfg, logger)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := srv.Run(ctx); err != nil {
				t.Fatalf("Run: %v", err)
			}

			logs := logBuf.String()
			if tt.wantWarning && !strings.Contains(logs, `"level":"WARN"`) {
				t.Fatalf("warning log missing WARN record: %s", logs)
			}
			if !tt.wantWarning && strings.Contains(logs, `"level":"WARN"`) {
				t.Fatalf("configured API token unexpectedly logged a warning: %s", logs)
			}
			if tt.apiValue != "" && strings.Contains(logs, tt.apiValue) {
				t.Fatalf("startup logs contain API token value")
			}
		})
	}
}

func TestGRPCHealth(t *testing.T) {
	cfg := testMemoryConfig()
	limits, err := cfg.Limits()
	if err != nil {
		t.Fatal(err)
	}

	blocker := &blockingLimiter{entered: make(chan struct{}), release: make(chan struct{})}
	close(blocker.release)
	var unavailable atomic.Bool
	unavailable.Store(true)
	ready := func(context.Context) error {
		if unavailable.Load() {
			return errors.New("backend unavailable")
		}
		return nil
	}
	srv, err := newWithLimiter(cfg, limits, slog.New(slog.NewJSONHandler(io.Discard, nil)), blocker, ready, nil)
	if err != nil {
		t.Fatalf("newWithLimiter: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	go func() { runErrCh <- srv.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-runErrCh; err != nil {
			t.Errorf("Run: %v", err)
		}
	}()

	conn, err := grpc.NewClient(
		"passthrough:///"+srv.GRPCAddr(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	defer func() { _ = conn.Close() }()

	client := healthpb.NewHealthClient(conn)
	req := &healthpb.HealthCheckRequest{Service: ratelimitdv1.RateLimitService_ServiceDesc.ServiceName}
	resp, err := client.Check(ctx, req)
	if err != nil {
		t.Fatalf("health Check while backend is unavailable: %v", err)
	}
	if resp.GetStatus() != healthpb.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("health status = %s, want NOT_SERVING", resp.GetStatus())
	}

	unavailable.Store(false)
	srv.updateHealth(context.Background())
	resp, err = client.Check(ctx, req)
	if err != nil {
		t.Fatalf("health Check after backend recovers: %v", err)
	}
	if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("health status = %s, want SERVING", resp.GetStatus())
	}
}

func TestGRPCGracefulStopTimeoutStopsRPC(t *testing.T) {
	cfg := testMemoryConfig()
	cfg.Server.ShutdownTimeout = 100 * time.Millisecond
	limits, err := cfg.Limits()
	if err != nil {
		t.Fatal(err)
	}

	finished := make(chan struct{})
	blocker := &blockingLimiter{
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
		finished: finished,
	}
	t.Cleanup(func() {
		close(blocker.release)
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("active handler did not exit after releasing the limiter")
		}
	})
	srv, err := newWithLimiter(cfg, limits, slog.New(slog.NewJSONHandler(io.Discard, nil)), blocker, nil, nil)
	if err != nil {
		t.Fatalf("newWithLimiter: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	go func() { runErrCh <- srv.Run(ctx) }()
	defer cancel()

	conn, err := grpc.NewClient(
		"passthrough:///"+srv.GRPCAddr(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	defer func() { _ = conn.Close() }()

	rpcDone := make(chan error, 1)
	go func() {
		_, err := ratelimitdv1.NewRateLimitServiceClient(conn).Check(
			context.Background(),
			&ratelimitdv1.CheckRequest{Policy: "burst2", Key: "blocked"},
		)
		rpcDone <- err
	}()
	<-blocker.entered
	cancel()

	select {
	case err := <-runErrCh:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Run err = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not stop the active gRPC call after shutdown timeout")
	}
	select {
	case err := <-rpcDone:
		if err == nil {
			t.Fatal("active gRPC call succeeded after forced shutdown")
		}
	case <-time.After(time.Second):
		t.Fatal("active gRPC call did not finish after forced shutdown")
	}
}

func TestStartupLogNeverContainsToken(t *testing.T) {
	cfg := testMemoryConfig()
	cfg.Server.APIToken = "s3cret-test"
	cfg.Backend.Redis.Password = "redis-password-test"
	cfg.Policies = append(cfg.Policies, config.PolicyConfig{
		Name:      "alpha",
		Algorithm: "gcra",
		Rate:      2,
		Period:    time.Second,
		Burst:     2,
	})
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
	t.Cleanup(func() {
		if err := internalSrv.limiter.Close(); err != nil {
			t.Errorf("close limiter: %v", err)
		}
		_ = internalSrv.httpLn.Close()
		_ = internalSrv.grpcLn.Close()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := internalSrv.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	output := logBuf.String()
	for _, secret := range []string{"s3cret-test", "redis-password-test"} {
		if strings.Contains(output, secret) {
			t.Fatalf("startup log contains secret %q: %s", secret, output)
		}
	}
	for _, want := range []string{
		`"auth_enabled":true`,
		`"backend":"memory"`,
		`"policies":["alpha","burst2"]`,
	} {
		if !strings.Contains(output, want) {
			t.Errorf("startup log missing %q: %s", want, output)
		}
	}
}

type blockingLimiter struct {
	once     sync.Once
	entered  chan struct{}
	release  chan struct{}
	finished chan struct{}
}

func (b *blockingLimiter) Allow(_ context.Context, _ string, limit ratelimit.Limit, _ int64) (ratelimit.Decision, error) {
	if b.finished != nil {
		defer close(b.finished)
	}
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

func TestFailOpenWhenRedisDies(t *testing.T) {
	testRedisFailureMode(t, "allow")
}

func TestFailClosedWhenRedisDies(t *testing.T) {
	testRedisFailureMode(t, "deny")
}

func testRedisFailureMode(t *testing.T, onBackendError string) {
	t.Helper()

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
	cfg.OnBackendError = onBackendError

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

	healthyResp, err := doCheckRequest(ctx, srv.HTTPAddr(), `{"policy":"burst2","key":"u1"}`)
	if err != nil {
		t.Fatalf("healthy check: %v", err)
	}
	var healthyBody struct {
		Allowed  bool `json:"allowed"`
		Degraded bool `json:"degraded"`
	}
	if err := json.NewDecoder(healthyResp.Body).Decode(&healthyBody); err != nil {
		_ = healthyResp.Body.Close()
		t.Fatalf("decode healthy check: %v", err)
	}
	_ = healthyResp.Body.Close()
	if healthyResp.StatusCode != http.StatusOK || !healthyBody.Allowed || healthyBody.Degraded {
		t.Fatalf("healthy check = status %d, body %+v; want 200, allowed=true, degraded=false",
			healthyResp.StatusCode, healthyBody)
	}

	mr.Close()

	outageResp, err := doCheckRequest(ctx, srv.HTTPAddr(), `{"policy":"burst2","key":"u1"}`)
	if err != nil {
		t.Fatalf("outage check: %v", err)
	}
	defer func() { _ = outageResp.Body.Close() }()

	if onBackendError == "allow" {
		var body struct {
			Allowed   bool  `json:"allowed"`
			Degraded  bool  `json:"degraded"`
			Remaining int64 `json:"remaining"`
		}
		if err := json.NewDecoder(outageResp.Body).Decode(&body); err != nil {
			t.Fatalf("decode degraded check: %v", err)
		}
		if outageResp.StatusCode != http.StatusOK || !body.Allowed || !body.Degraded || body.Remaining != -1 {
			t.Fatalf("degraded check = status %d, body %+v; want 200, allowed=true, degraded=true, remaining=-1",
				outageResp.StatusCode, body)
		}

		metricsReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+srv.HTTPAddr()+"/metrics", nil)
		if err != nil {
			t.Fatalf("create metrics request: %v", err)
		}
		metricsResp, err := http.DefaultClient.Do(metricsReq)
		if err != nil {
			t.Fatalf("GET /metrics: %v", err)
		}
		metricsBody, err := io.ReadAll(metricsResp.Body)
		_ = metricsResp.Body.Close()
		if err != nil {
			t.Fatalf("read /metrics: %v", err)
		}
		if metricsResp.StatusCode != http.StatusOK {
			t.Fatalf("/metrics status = %d, want 200", metricsResp.StatusCode)
		}
		const wantMetric = `ratelimitd_decisions_total{algorithm="token_bucket",policy="burst2",result="degraded"} 1`
		if !strings.Contains(string(metricsBody), wantMetric) {
			t.Fatalf("/metrics missing %q", wantMetric)
		}
		if !strings.Contains(string(metricsBody), `ratelimitd_backend_errors_total{backend="redis",kind="error"} 1`) {
			t.Fatalf("/metrics missing redis backend error: %s", metricsBody)
		}
	} else {
		var eb struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.NewDecoder(outageResp.Body).Decode(&eb); err != nil {
			t.Fatalf("decode fail-closed check: %v", err)
		}
		if outageResp.StatusCode != http.StatusServiceUnavailable || eb.Error.Code != "unavailable" {
			t.Fatalf("fail-closed check = status %d, error.code %q; want 503, unavailable",
				outageResp.StatusCode, eb.Error.Code)
		}
	}

	readyReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+srv.HTTPAddr()+"/readyz", nil)
	if err != nil {
		t.Fatalf("create readyz request: %v", err)
	}
	readyClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	readyResp, err := readyClient.Do(readyReq)
	if err != nil {
		t.Fatalf("GET /readyz: %v", err)
	}
	_ = readyResp.Body.Close()
	if readyResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("/readyz during outage = %d, want 503", readyResp.StatusCode)
	}
}

func TestRecoveredPanicStatusRecordedByGRPCMetrics(t *testing.T) {
	srv, conn, _, _ := startServer(t, panicLimiter{}, nil, nil, nil, time.Second)
	_, err := ratelimitdv1.NewRateLimitServiceClient(conn).Check(context.Background(), &ratelimitdv1.CheckRequest{
		Policy: "burst2",
		Key:    "panic-boom",
	})
	if status.Code(err) != codes.Internal {
		t.Fatalf("Check status = %s, want Internal", status.Code(err))
	}
	body := scrapeServerMetrics(t, srv.HTTPAddr())
	if !strings.Contains(body, `ratelimitd_request_duration_seconds_count{code="Internal",transport="grpc"} 1`) {
		t.Fatalf("/metrics missing recovered gRPC Internal request: %s", body)
	}
}

func TestRecoveredPanicStatusRecordedByHTTPMetrics(t *testing.T) {
	srv, _, _, _ := startServer(t, panicLimiter{}, nil, nil, nil, time.Second)
	resp, err := doCheckRequest(context.Background(), srv.HTTPAddr(), `{"policy":"burst2","key":"panic-boom"}`)
	if err != nil {
		t.Fatalf("HTTP check: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("HTTP status = %d, want 500", resp.StatusCode)
	}
	body := scrapeServerMetrics(t, srv.HTTPAddr())
	if !strings.Contains(body, `ratelimitd_request_duration_seconds_count{code="500",transport="http"} 1`) {
		t.Fatalf("/metrics missing recovered HTTP 500 request: %s", body)
	}
}

func TestMemoryKeyGaugeIsWiredThroughServer(t *testing.T) {
	store := memory.New(memory.Options{SweepInterval: -1})
	srv, _, _, _ := startServer(t, store, nil, nil, nil, time.Second)
	resp, err := doCheckRequest(context.Background(), srv.HTTPAddr(), `{"policy":"burst2","key":"memory-key"}`)
	if err != nil {
		t.Fatalf("HTTP check: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP status = %d, want 200", resp.StatusCode)
	}
	body := scrapeServerMetrics(t, srv.HTTPAddr())
	if !strings.Contains(body, "ratelimitd_memory_keys 1") {
		t.Fatalf("/metrics memory key gauge missing value 1: %s", body)
	}
}

func TestAllowedCheckRecordsBackendDuration(t *testing.T) {
	store := memory.New(memory.Options{SweepInterval: -1})
	srv, _, _, _ := startServer(t, store, nil, nil, nil, time.Second)
	resp, err := doCheckRequest(context.Background(), srv.HTTPAddr(), `{"policy":"burst2","key":"duration-key"}`)
	if err != nil {
		t.Fatalf("HTTP check: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP status = %d, want 200", resp.StatusCode)
	}
	body := scrapeServerMetrics(t, srv.HTTPAddr())
	if !strings.Contains(body, `ratelimitd_backend_duration_seconds_count{algorithm="token_bucket",backend="memory"} 1`) {
		t.Fatalf("/metrics missing successful backend duration observation: %s", body)
	}
}

type panicStreamService interface {
	PanicStream(grpc.ServerStream) error
}

type panicStreamServer struct{}

func (*panicStreamServer) PanicStream(grpc.ServerStream) error {
	panic("test stream panic")
}

var panicStreamServiceDesc = grpc.ServiceDesc{
	ServiceName: "ratelimitd.test.PanicStreamService",
	HandlerType: (*panicStreamService)(nil),
	Streams: []grpc.StreamDesc{
		{
			StreamName:    "PanicStream",
			Handler:       panicStreamHandler,
			ServerStreams: true,
			ClientStreams: true,
		},
	},
}

func panicStreamHandler(srv any, stream grpc.ServerStream) error {
	return srv.(panicStreamService).PanicStream(stream)
}

func TestStreamRecoverIsWiredThroughServer(t *testing.T) {
	srv, conn, _, _ := startServer(t, panicLimiter{}, nil, nil, func(srv *Server) {
		srv.grpcServer.RegisterService(&panicStreamServiceDesc, &panicStreamServer{})
	}, time.Second)
	stream, err := conn.NewStream(context.Background(), &panicStreamServiceDesc.Streams[0],
		"/ratelimitd.test.PanicStreamService/PanicStream")
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("CloseSend: %v", err)
	}
	if err := stream.RecvMsg(&emptypb.Empty{}); status.Code(err) != codes.Internal {
		t.Fatalf("RecvMsg error = %v, want Internal", err)
	}
	if _, err := ratelimitdv1.NewRateLimitServiceClient(conn).Check(context.Background(),
		&ratelimitdv1.CheckRequest{Policy: "burst2", Key: "still-serving"}); err != nil {
		t.Fatalf("server not serving after stream panic: %v", err)
	}
	if body := scrapeServerMetrics(t, srv.HTTPAddr()); body == "" {
		t.Fatal("empty /metrics response after stream panic")
	}
}

func scrapeServerMetrics(t *testing.T, addr string) string {
	t.Helper()
	resp, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /metrics: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", resp.StatusCode)
	}
	return string(body)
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

// panicLimiter panics for the key "boom" and allows everything else.
type panicLimiter struct{}

func (panicLimiter) Allow(_ context.Context, key string, limit ratelimit.Limit, _ int64) (ratelimit.Decision, error) {
	if strings.HasSuffix(key, "boom") {
		panic("panic-value " + key)
	}
	return ratelimit.Decision{Allowed: true, Limit: limit.Capacity()}, nil
}

func (panicLimiter) Close() error { return nil }

// startServer runs a memory-config server around l and returns a connected
// client. cancel starts shutdown; done receives Run's result.
func startServer(t *testing.T, l ratelimit.Limiter, ready func(context.Context) error, logger *slog.Logger,
	setup func(*Server), timeout time.Duration,
) (srv *Server, conn *grpc.ClientConn, cancel context.CancelFunc, done chan error) {
	t.Helper()
	cfg := testMemoryConfig()
	cfg.Server.ShutdownTimeout = timeout
	limits, err := cfg.Limits()
	if err != nil {
		t.Fatal(err)
	}
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	srv, err = newWithLimiter(cfg, limits, logger, l, ready, nil)
	if err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(srv)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		done <- srv.Run(ctx)
	}()
	conn, err = grpc.NewClient("passthrough:///"+srv.GRPCAddr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = conn.Close()
		<-stopped
	})
	return srv, conn, cancel, done
}

func TestGRPCPanicRecovered(t *testing.T) {
	var logBuf bytes.Buffer
	srv, conn, cancel, done := startServer(t, panicLimiter{}, nil,
		slog.New(slog.NewJSONHandler(&logBuf, nil)), nil, time.Second)
	client := ratelimitdv1.NewRateLimitServiceClient(conn)
	ctx := context.Background()

	_, err := client.Check(ctx, &ratelimitdv1.CheckRequest{Policy: "burst2", Key: "secret-boom"})
	if status.Code(err) != codes.Internal || status.Convert(err).Message() != "internal server error" {
		t.Fatalf("error = %v, want generic Internal", err)
	}

	if _, err := client.Check(ctx, &ratelimitdv1.CheckRequest{Policy: "burst2", Key: "ok"}); err != nil {
		t.Fatalf("gRPC after panic: %v", err)
	}
	resp, err := doCheckRequest(ctx, srv.HTTPAddr(), `{"policy":"burst2","key":"ok"}`)
	if err != nil {
		t.Fatalf("HTTP after panic: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP after panic status = %d, want 200", resp.StatusCode)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "/ratelimitd.v1.RateLimitService/Check") {
		t.Fatalf("panic log lacks the method: %s", logs)
	}
	if strings.Contains(logs, "secret-boom") || strings.Contains(logs, "panic-value") {
		t.Fatalf("panic log leaks the request or panic value: %s", logs)
	}
}

// rawCodec sends pre-encoded bytes, bypassing protobuf's UTF-8 validation.
type rawCodec struct{}

func (rawCodec) Marshal(v any) ([]byte, error) { return v.([]byte), nil }
func (rawCodec) Unmarshal([]byte, any) error   { return nil }
func (rawCodec) Name() string                  { return "proto" }

type countingLimiter struct {
	panicLimiter
	calls atomic.Int64
}

func (c *countingLimiter) Allow(ctx context.Context, key string, l ratelimit.Limit, n int64) (ratelimit.Decision, error) {
	c.calls.Add(1)
	return c.panicLimiter.Allow(ctx, key, l, n)
}

// The protobuf runtime rejects invalid UTF-8 before the handler runs
// (ARCHITECTURE §7.2).
func TestGRPCInvalidUTF8OnWire(t *testing.T) {
	limiter := &countingLimiter{}
	_, conn, _, _ := startServer(t, limiter, nil, nil, nil, time.Second)

	send := func(key byte) error {
		body := append([]byte{0x0a, 6}, "burst2"...) // field 1: policy
		body = append(body, 0x12, 1, key)            // field 2: key
		return conn.Invoke(context.Background(), ratelimitdv1.RateLimitService_Check_FullMethodName,
			body, &struct{}{}, grpc.ForceCodec(rawCodec{}))
	}

	if err := send(0xff); status.Code(err) != codes.Internal {
		t.Fatalf("invalid UTF-8 status = %s, want Internal", status.Code(err))
	}
	if n := limiter.calls.Load(); n != 0 {
		t.Fatalf("store called %d times for an invalid UTF-8 key, want 0", n)
	}
	// Control: the same encoding with a valid key does reach the store.
	if err := send('a'); err != nil || limiter.calls.Load() != 1 {
		t.Fatalf("control: err = %v, store calls = %d, want nil and 1", err, limiter.calls.Load())
	}
}

func TestShutdownNotHeldByHealthWatch(t *testing.T) {
	_, conn, cancel, done := startServer(t, panicLimiter{}, nil, nil, nil, 5*time.Second)
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()

	watch, err := healthpb.NewHealthClient(conn).Watch(ctx, &healthpb.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := watch.Recv(); err != nil || resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("first Watch = %v, %v, want SERVING", resp, err)
	}
	cancel()

	if resp, err := watch.Recv(); err != nil || resp.GetStatus() != healthpb.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("Watch during shutdown = %v, %v, want NOT_SERVING", resp, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("idle health watcher delayed shutdown")
	}
}

func TestShutdownNotHeldByReflectionStream(t *testing.T) {
	_, conn, cancel, done := startServer(t, panicLimiter{}, nil, nil, nil, 5*time.Second)
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()

	stream, err := reflectionpb.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&reflectionpb.ServerReflectionRequest{
		MessageRequest: &reflectionpb.ServerReflectionRequest_ListServices{},
	}); err != nil {
		t.Fatal(err)
	}
	resp, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range resp.GetListServicesResponse().GetService() {
		names = append(names, s.GetName())
	}
	if !strings.Contains(strings.Join(names, " "), ratelimitdv1.RateLimitService_ServiceDesc.ServiceName) {
		t.Fatalf("reflected services = %v", names)
	}
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("idle reflection stream delayed shutdown")
	}
}

func TestGRPCGracefulDrain(t *testing.T) {
	limiter := &blockingLimiter{entered: make(chan struct{}), release: make(chan struct{})}
	_, conn, cancel, done := startServer(t, limiter, nil, nil, nil, 5*time.Second)

	rpcDone := make(chan error, 1)
	go func() {
		_, err := ratelimitdv1.NewRateLimitServiceClient(conn).Check(context.Background(),
			&ratelimitdv1.CheckRequest{Policy: "burst2", Key: "slow"})
		rpcDone <- err
	}()
	<-limiter.entered
	cancel()

	// The call must stay pending while shutdown is in progress.
	select {
	case err := <-rpcDone:
		t.Fatalf("in-flight call ended during shutdown: %v", err)
	case err := <-done:
		t.Fatalf("Run returned with a call in flight: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(limiter.release)

	if err := <-rpcDone; err != nil {
		t.Fatalf("in-flight call failed: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// joinLimiter returns shortly after its request is cancelled, or only when
// release is closed if stuck. It records whether Close came after Allow ended.
type joinLimiter struct {
	stuck               bool
	entered, release    chan struct{}
	returned            atomic.Bool
	closed, closedEarly atomic.Bool
}

func (l *joinLimiter) Allow(ctx context.Context, _ string, _ ratelimit.Limit, _ int64) (ratelimit.Decision, error) {
	close(l.entered)
	if l.stuck {
		<-l.release
	} else {
		<-ctx.Done()
		<-time.After(50 * time.Millisecond) // simulated cleanup work
	}
	l.returned.Store(true)
	return ratelimit.Decision{}, ctx.Err()
}

func (l *joinLimiter) Close() error {
	l.closedEarly.Store(!l.returned.Load())
	l.closed.Store(true)
	return nil
}

func TestShutdownJoinsHandlersBeforeClosingBackend(t *testing.T) {
	for _, transport := range []string{"grpc", "http"} {
		for _, stuck := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stuck=%v", transport, stuck), func(t *testing.T) {
				l := &joinLimiter{stuck: stuck, entered: make(chan struct{}), release: make(chan struct{})}
				t.Cleanup(func() { close(l.release) })
				srv, conn, cancel, done := startServer(t, l, nil, nil, nil, 100*time.Millisecond)

				go func() {
					if transport == "grpc" {
						_, _ = ratelimitdv1.NewRateLimitServiceClient(conn).Check(context.Background(),
							&ratelimitdv1.CheckRequest{Policy: "burst2", Key: "k"})
						return
					}
					resp, err := doCheckRequest(context.Background(), srv.HTTPAddr(), `{"policy":"burst2","key":"k"}`)
					if err == nil {
						_ = resp.Body.Close()
					}
				}()
				<-l.entered
				cancel()

				if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Run err = %v, want context.DeadlineExceeded", err)
				}
				if stuck && l.closed.Load() {
					t.Fatal("backend closed under a running handler")
				}
				if !stuck && (!l.closed.Load() || l.closedEarly.Load()) {
					t.Fatalf("closed = %v, closed before handler returned = %v", l.closed.Load(), l.closedEarly.Load())
				}
			})
		}
	}
}

func TestGRPCHealthFollowsBackend(t *testing.T) {
	var down atomic.Bool
	ready := func(ctx context.Context) error {
		if d, ok := ctx.Deadline(); !ok || time.Until(d) > healthCheckTimeout {
			return errors.New("ping without the health check timeout")
		}
		if down.Load() {
			return errors.New("backend unavailable")
		}
		return nil
	}
	_, conn, cancel, done := startServer(t, panicLimiter{}, ready, nil,
		func(s *Server) { s.healthInterval = 5 * time.Millisecond }, 5*time.Second)
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()

	var watches []healthpb.Health_WatchClient
	for _, service := range []string{"", ratelimitdv1.RateLimitService_ServiceDesc.ServiceName} {
		w, err := healthpb.NewHealthClient(conn).Watch(ctx, &healthpb.HealthCheckRequest{Service: service})
		if err != nil {
			t.Fatal(err)
		}
		watches = append(watches, w)
	}
	expect := func(step string, want healthpb.HealthCheckResponse_ServingStatus) {
		t.Helper()
		for i, w := range watches {
			resp, err := w.Recv()
			if err != nil || resp.GetStatus() != want {
				t.Fatalf("%s: watch %d = %v, %v, want %s", step, i, resp, err, want)
			}
		}
	}

	expect("startup", healthpb.HealthCheckResponse_SERVING)
	down.Store(true)
	expect("ping fails", healthpb.HealthCheckResponse_NOT_SERVING)
	down.Store(false)
	expect("recovery", healthpb.HealthCheckResponse_SERVING)
	cancel()
	expect("shutdown", healthpb.HealthCheckResponse_NOT_SERVING)
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func dialHTTP2(t *testing.T, addr string) (net.Conn, []byte) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	// Client preface followed by an empty SETTINGS frame.
	if _, err := io.WriteString(c, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00"); err != nil {
		t.Fatal(err)
	}
	ft, payload := readHTTP2Frame(t, c)
	if ft != 0x4 {
		t.Fatalf("first frame type = %d, want SETTINGS", ft)
	}
	return c, payload
}

func readHTTP2Frame(t *testing.T, c net.Conn) (frameType byte, payload []byte) {
	t.Helper()
	header := make([]byte, 9)
	if _, err := io.ReadFull(c, header); err != nil {
		t.Fatal(err)
	}
	payload = make([]byte, int(header[0])<<16|int(header[1])<<8|int(header[2]))
	if _, err := io.ReadFull(c, payload); err != nil {
		t.Fatal(err)
	}
	return header[3], payload
}

// The limits are advertised in the server's first HTTP/2 SETTINGS frame.
func TestGRPCAdvertisedLimits(t *testing.T) {
	srv, _, _, _ := startServer(t, panicLimiter{}, nil, nil, nil, time.Second)
	_, payload := dialHTTP2(t, srv.GRPCAddr())
	got := map[uint16]uint32{}
	for ; len(payload) >= 6; payload = payload[6:] {
		got[binary.BigEndian.Uint16(payload)] = binary.BigEndian.Uint32(payload[2:])
	}
	const maxConcurrentStreams, maxHeaderListSize = 0x3, 0x6
	if got[maxConcurrentStreams] != grpcMaxConcurrentStreams || got[maxHeaderListSize] != grpcMaxHeaderListSize {
		t.Fatalf("settings = %v, want streams %d and header list %d",
			got, grpcMaxConcurrentStreams, grpcMaxHeaderListSize)
	}
}

func TestStreamDrainDelay(t *testing.T) {
	_, conn, cancel, done := startServer(t, panicLimiter{}, nil, nil, nil, 5*time.Second)
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()

	stream, err := reflectionpb.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&reflectionpb.ServerReflectionRequest{
		MessageRequest: &reflectionpb.ServerReflectionRequest_ListServices{},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	cancel()
	if _, err := stream.Recv(); err == nil {
		t.Fatal("expected reflection stream to end on shutdown")
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Fatalf("stream ended after %s, want >= 50ms (streamDrainDelay=%s)", elapsed, streamDrainDelay)
	}
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestGRPCMaxConnectionIdle(t *testing.T) {
	prev := grpcMaxConnectionIdle
	grpcMaxConnectionIdle = 40 * time.Millisecond
	t.Cleanup(func() { grpcMaxConnectionIdle = prev })

	srv, _, _, _ := startServer(t, panicLimiter{}, nil, nil, nil, time.Second)
	c, _ := dialHTTP2(t, srv.GRPCAddr())
	// Send SETTINGS ACK so the connection handshake is complete.
	if _, err := c.Write([]byte{0, 0, 0, 0x4, 0x1, 0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(time.Second))
	for {
		ft, payload := readHTTP2Frame(t, c)
		if ft == 0x7 { // GOAWAY
			if len(payload) < 8 || string(payload[8:]) != "max_idle" {
				t.Fatalf("GOAWAY debug = %q, want max_idle", string(payload[8:]))
			}
			return
		}
	}
}

func TestGRPCKeepaliveRejectsFrequentPings(t *testing.T) {
	srv, _, _, _ := startServer(t, panicLimiter{}, nil, nil, nil, time.Second)
	c, _ := dialHTTP2(t, srv.GRPCAddr())

	// Send 4 PING frames back-to-back (0ms apart, violating MinTime=10s).
	// grpc-go allows maxPingStrikes=2 before sending GOAWAY(ENHANCE_YOUR_CALM).
	ping := []byte{0, 0, 8, 0x6, 0, 0, 0, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8}
	for i := range 4 {
		ping[16] = byte(i)
		if _, err := c.Write(ping); err != nil {
			t.Fatal(err)
		}
	}
	for {
		ft, payload := readHTTP2Frame(t, c)
		if ft != 0x7 { // wait for GOAWAY
			continue
		}
		if len(payload) < 8 {
			t.Fatalf("short GOAWAY payload: %d bytes", len(payload))
		}
		errCode := binary.BigEndian.Uint32(payload[4:8])
		const enhanceYourCalm = 0xb
		if errCode != enhanceYourCalm {
			t.Fatalf("GOAWAY error code = %#x, want ENHANCE_YOUR_CALM (%#x)", errCode, enhanceYourCalm)
		}
		if debug := string(payload[8:]); debug != "too_many_pings" {
			t.Fatalf("GOAWAY debug = %q, want too_many_pings", debug)
		}
		return
	}
}
