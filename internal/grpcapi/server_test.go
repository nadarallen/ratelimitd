package grpcapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/clock"
	ratelimitdv1 "github.com/nadarallen/ratelimitd/gen/ratelimitd/v1"
	"github.com/nadarallen/ratelimitd/internal/auth"
	"github.com/nadarallen/ratelimitd/internal/httpapi"
	"github.com/nadarallen/ratelimitd/internal/metrics"
	"github.com/nadarallen/ratelimitd/internal/service"
	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/nadarallen/ratelimitd/ratelimit/memory"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

const testPolicy = "burst1"

func testChecker(t *testing.T, limiter ratelimit.Limiter, failOpen bool) *service.Checker {
	t.Helper()
	return service.NewChecker(map[string]ratelimit.Limit{
		testPolicy: {
			Algorithm: ratelimit.TokenBucket,
			Rate:      1,
			Period:    time.Minute,
			Burst:     1,
		},
	}, limiter, failOpen, nil)
}

func newBufconnClient(t *testing.T, checker *service.Checker) ratelimitdv1.RateLimitServiceClient {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(
		grpc.MaxRecvMsgSize(4096),
		grpc.UnaryInterceptor(auth.UnaryInterceptor("")),
	)
	Register(server, checker)
	go func() {
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
	})

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return listener.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return ratelimitdv1.NewRateLimitServiceClient(conn)
}

func TestGRPCCheckAllowedAndDenied(t *testing.T) {
	store := memory.New(memory.Options{SweepInterval: -1})
	t.Cleanup(func() { _ = store.Close() })
	client := newBufconnClient(t, testChecker(t, store, false))

	ctx := context.Background()
	first, err := client.Check(ctx, &ratelimitdv1.CheckRequest{Policy: testPolicy, Key: "client"})
	if err != nil {
		t.Fatalf("first Check: %v", err)
	}
	if !first.GetAllowed() || first.GetLimit() != 1 {
		t.Fatalf("first response = %+v, want allowed with limit 1", first)
	}

	second, err := client.Check(ctx, &ratelimitdv1.CheckRequest{Policy: testPolicy, Key: "client"})
	if err != nil {
		t.Fatalf("second Check: %v", err)
	}
	if second.GetAllowed() || second.GetRetryAfter() == nil || second.GetRetryAfter().AsDuration() <= 0 {
		t.Fatalf("second response = %+v, want denied with retry_after > 0", second)
	}
}

func TestGRPCMaxRecvMessageSize(t *testing.T) {
	store := memory.New(memory.Options{SweepInterval: -1})
	t.Cleanup(func() { _ = store.Close() })
	client := newBufconnClient(t, testChecker(t, store, false))

	_, err := client.Check(context.Background(), &ratelimitdv1.CheckRequest{
		Policy: testPolicy,
		Key:    strings.Repeat("x", 4096),
	})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("status code = %s, want %s", status.Code(err), codes.ResourceExhausted)
	}
}

type errorLimiter struct{ err error }

func (l errorLimiter) Allow(context.Context, string, ratelimit.Limit, int64) (ratelimit.Decision, error) {
	return ratelimit.Decision{}, l.err
}

func (errorLimiter) Close() error { return nil }

func TestGRPCErrorCodes(t *testing.T) {
	store := memory.New(memory.Options{SweepInterval: -1})
	t.Cleanup(func() { _ = store.Close() })

	tests := []struct {
		name      string
		checker   *service.Checker
		request   *ratelimitdv1.CheckRequest
		wantCode  codes.Code
		clientKey string
	}{
		{
			name:      "unknown policy",
			checker:   testChecker(t, store, false),
			request:   &ratelimitdv1.CheckRequest{Policy: "missing", Key: "must-not-leak"},
			wantCode:  codes.NotFound,
			clientKey: "must-not-leak",
		},
		{
			name:     "empty key",
			checker:  testChecker(t, store, false),
			request:  &ratelimitdv1.CheckRequest{Policy: testPolicy},
			wantCode: codes.InvalidArgument,
		},
		{
			name:      "replacement rune key",
			checker:   testChecker(t, store, false),
			request:   &ratelimitdv1.CheckRequest{Policy: testPolicy, Key: "\uFFFD"},
			wantCode:  codes.InvalidArgument,
			clientKey: "\uFFFD",
		},
		{
			name:      "oversized key",
			checker:   testChecker(t, store, false),
			request:   &ratelimitdv1.CheckRequest{Policy: testPolicy, Key: strings.Repeat("x", ratelimit.MaxKeyLen+1)},
			wantCode:  codes.InvalidArgument,
			clientKey: strings.Repeat("x", ratelimit.MaxKeyLen+1),
		},
		{
			name:      "fail closed backend",
			checker:   testChecker(t, errorLimiter{err: errors.New("backend failure")}, false),
			request:   &ratelimitdv1.CheckRequest{Policy: testPolicy, Key: "backend-secret"},
			wantCode:  codes.Unavailable,
			clientKey: "backend-secret",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newBufconnClient(t, tc.checker)
			_, err := client.Check(context.Background(), tc.request)
			if err == nil {
				t.Fatal("Check succeeded, want a status error")
			}
			got := status.Code(err)
			if got != tc.wantCode {
				t.Fatalf("status code = %s, want %s", got, tc.wantCode)
			}
			if strings.Contains(status.Convert(err).Message(), tc.clientKey) && tc.clientKey != "" {
				t.Fatal("status message contains the client key")
			}
		})
	}
}

func TestGRPCRejectsInvalidUTF8AndReplacementCharacter(t *testing.T) {
	store := memory.New(memory.Options{SweepInterval: -1})
	t.Cleanup(func() { _ = store.Close() })
	server := rateLimitServer{checker: testChecker(t, store, false)}

	for _, key := range []string{"\xff", "\uFFFD"} {
		_, err := server.Check(context.Background(), &ratelimitdv1.CheckRequest{
			Policy: testPolicy,
			Key:    key,
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("key %q status = %s, want %s", key, status.Code(err), codes.InvalidArgument)
		}
	}
}

func TestHTTPAndGRPCAgree(t *testing.T) {
	// A frozen clock makes both transports see the same instant.
	fake := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	// A period that is not a whole number of milliseconds exercises rounding.
	limits := map[string]ratelimit.Limit{
		testPolicy: {Algorithm: ratelimit.TokenBucket, Rate: 7, Period: time.Minute, Burst: 3},
	}
	newStore := func() ratelimit.Limiter {
		store := memory.New(memory.Options{SweepInterval: -1, Clock: fake})
		t.Cleanup(func() { _ = store.Close() })
		return store
	}

	type decision struct {
		Allowed      bool  `json:"allowed"`
		Limit        int64 `json:"limit"`
		Remaining    int64 `json:"remaining"`
		RetryAfterMS int64 `json:"retry_after_ms"`
		ResetAfterMS int64 `json:"reset_after_ms"`
		Degraded     bool  `json:"degraded"`
	}
	ceilMS := func(d time.Duration) int64 {
		return int64((d + time.Millisecond - 1) / time.Millisecond)
	}

	for name, limiter := range map[string]ratelimit.Limiter{
		"healthy":   newStore(),
		"fail open": errorLimiter{err: errors.New("backend failure")},
	} {
		t.Run(name, func(t *testing.T) {
			checker := service.NewChecker(limits, limiter, true, nil)
			client := newBufconnClient(t, checker)
			handler := httpapi.NewHandler(checker, nil, httpapi.Options{})

			// Separate keys, same sequence: the fourth request is denied.
			for i := 0; i < 4; i++ {
				req := httptest.NewRequest(http.MethodPost, "/v1/check",
					strings.NewReader(`{"policy":"burst1","key":"http-client"}`))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("HTTP status = %d, want 200", rec.Code)
				}
				var want decision
				if err := json.Unmarshal(rec.Body.Bytes(), &want); err != nil {
					t.Fatalf("decode HTTP response: %v", err)
				}

				res, err := client.Check(context.Background(),
					&ratelimitdv1.CheckRequest{Policy: testPolicy, Key: "grpc-client"})
				if err != nil {
					t.Fatalf("gRPC Check: %v", err)
				}
				got := decision{
					Allowed:      res.GetAllowed(),
					Limit:        res.GetLimit(),
					Remaining:    res.GetRemaining(),
					RetryAfterMS: ceilMS(res.GetRetryAfter().AsDuration()),
					ResetAfterMS: ceilMS(res.GetResetAfter().AsDuration()),
					Degraded:     res.GetDegraded(),
				}
				if got != want {
					t.Fatalf("request %d: gRPC %+v, HTTP %+v", i, got, want)
				}
			}
		})
	}
}

func TestToStatusHidesInternalErrors(t *testing.T) {
	got := status.Convert(toStatus(errors.New("dial 10.0.0.1: secret detail")))
	if got.Code() != codes.Internal || got.Message() != "internal server error" {
		t.Fatalf("status = %s %q, want generic Internal", got.Code(), got.Message())
	}
}

// slowLimiter returns only once the request context ends.
type slowLimiter struct{ errorLimiter }

func (slowLimiter) Allow(ctx context.Context, _ string, _ ratelimit.Limit, _ int64) (ratelimit.Decision, error) {
	<-ctx.Done()
	return ratelimit.Decision{}, ctx.Err()
}

func TestGRPCCallerDeadline(t *testing.T) {
	client := newBufconnClient(t, testChecker(t, slowLimiter{}, false))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := client.Check(ctx, &ratelimitdv1.CheckRequest{Policy: testPolicy, Key: "k"})
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("status = %s, want DeadlineExceeded", status.Code(err))
	}
}

func TestGRPCStreamPanicRecovered(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(grpc.StreamInterceptor(StreamRecover(logger)))

	const serviceName = "ratelimitd.test.PanicStream"
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: serviceName,
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{{
			StreamName: "Boom",
			Handler: func(any, grpc.ServerStream) error {
				panic("secret-stream-panic-value")
			},
			ServerStreams: true,
		}},
	}, struct{}{})

	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
	})

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return listener.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	stream, err := conn.NewStream(context.Background(), &grpc.StreamDesc{ServerStreams: true}, "/"+serviceName+"/Boom")
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	var dummy struct{}
	err = stream.RecvMsg(&dummy)
	if status.Code(err) != codes.Internal || status.Convert(err).Message() != "internal server error" {
		t.Fatalf("stream error = %v, want generic Internal", err)
	}

	logs := logBuf.String()
	if !strings.Contains(logs, "/"+serviceName+"/Boom") {
		t.Fatalf("panic log lacks method name: %s", logs)
	}
	if strings.Contains(logs, "secret-stream-panic-value") {
		t.Fatalf("panic log leaked panic value: %s", logs)
	}
}

func TestGRPCUnaryMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	store := memory.New(memory.Options{SweepInterval: -1})
	t.Cleanup(func() { _ = store.Close() })

	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(grpc.UnaryInterceptor(UnaryMetrics(m)))
	Register(server, service.NewChecker(map[string]ratelimit.Limit{
		testPolicy: {Algorithm: ratelimit.TokenBucket, Rate: 1, Period: time.Minute, Burst: 1},
	}, store, false, m))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
	})

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return listener.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	client := ratelimitdv1.NewRateLimitServiceClient(conn)
	if _, err := client.Check(context.Background(), &ratelimitdv1.CheckRequest{Policy: testPolicy, Key: "k"}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Check(context.Background(), &ratelimitdv1.CheckRequest{Policy: "missing", Key: "k"}); status.Code(err) != codes.NotFound {
		t.Fatalf("err = %v, want NotFound", err)
	}
	if n := testutil.CollectAndCount(reg, "ratelimitd_request_duration_seconds"); n != 2 {
		t.Fatalf("request duration label sets = %d, want 2 (OK and NotFound)", n)
	}
}
