package grpcapi

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ratelimitdv1 "github.com/nadarallen/ratelimitd/gen/ratelimitd/v1"
	"github.com/nadarallen/ratelimitd/internal/httpapi"
	"github.com/nadarallen/ratelimitd/internal/service"
	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/nadarallen/ratelimitd/ratelimit/memory"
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
	}, limiter, failOpen)
}

func newBufconnClient(t *testing.T, checker *service.Checker) ratelimitdv1.RateLimitServiceClient {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(
		grpc.MaxRecvMsgSize(4096),
		grpc.UnaryInterceptor(UnaryAuth("")),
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
	store := memory.New(memory.Options{SweepInterval: -1})
	t.Cleanup(func() { _ = store.Close() })
	checker := testChecker(t, store, false)
	client := newBufconnClient(t, checker)
	handler := httpapi.NewHandler(checker, nil, httpapi.Options{})

	for i := 0; i < 3; i++ {
		httpReq := httptest.NewRequest(http.MethodPost, "/v1/check",
			strings.NewReader(`{"policy":"burst1","key":"http-client"}`))
		httpReq.Header.Set("Content-Type", "application/json")
		httpRec := httptest.NewRecorder()
		handler.ServeHTTP(httpRec, httpReq)
		if httpRec.Code != http.StatusOK {
			t.Fatalf("HTTP status = %d, want 200", httpRec.Code)
		}
		var httpResult struct {
			Allowed bool `json:"allowed"`
		}
		if err := json.Unmarshal(httpRec.Body.Bytes(), &httpResult); err != nil {
			t.Fatalf("decode HTTP response: %v", err)
		}

		grpcResult, err := client.Check(context.Background(), &ratelimitdv1.CheckRequest{
			Policy: testPolicy,
			Key:    "grpc-client",
		})
		if err != nil {
			t.Fatalf("gRPC Check: %v", err)
		}
		if grpcResult.GetAllowed() != httpResult.Allowed {
			t.Fatalf("HTTP allowed=%v, gRPC allowed=%v at request %d", httpResult.Allowed, grpcResult.GetAllowed(), i)
		}
	}
}
