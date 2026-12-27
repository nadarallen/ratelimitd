package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestCheck(t *testing.T) {
	tests := []struct {
		name   string
		header string
		token  string
		want   bool
	}{
		{name: "correct", header: "Bearer secret", token: "secret", want: true},
		{name: "case insensitive scheme", header: "bEaReR secret", token: "secret", want: true},
		{name: "wrong", header: "Bearer other", token: "secret"},
		{name: "missing bearer scheme", header: "secret", token: "secret"},
		{name: "different length", header: "Bearer longer-secret", token: "secret"},
		{name: "empty configured token", header: "", token: "", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Check(tt.header, tt.token); got != tt.want {
				t.Fatalf("Check(%q, %q) = %v, want %v", tt.header, tt.token, got, tt.want)
			}
		})
	}
}

func TestHTTPMiddlewareProtectsOnlyV1(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := HTTPMiddleware("secret", next)

	tests := []struct {
		name       string
		path       string
		authHeader string
		wantStatus int
	}{
		{name: "v1 without token", path: "/v1/check", wantStatus: http.StatusUnauthorized},
		{name: "v1 with token", path: "/v1/check", authHeader: "Bearer secret", wantStatus: http.StatusOK},
		{name: "health", path: "/healthz", wantStatus: http.StatusOK},
		{name: "metrics", path: "/metrics", wantStatus: http.StatusOK},
		{name: "double slash path trick", path: "//v1/check", wantStatus: http.StatusUnauthorized},
		{name: "dot segment path trick", path: "/v1/../v1/check", wantStatus: http.StatusUnauthorized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.test"+tt.path, nil)
			if tt.authHeader != "" {
				req.Header.Set("Authorization", tt.authHeader)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			if tt.wantStatus == http.StatusUnauthorized {
				if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
					t.Errorf("WWW-Authenticate = %q, want Bearer", got)
				}
				var body struct {
					Error struct {
						Code    string `json:"code"`
						Message string `json:"message"`
					} `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatalf("decode unauthorized response: %v", err)
				}
				if body.Error.Code != "unauthenticated" || body.Error.Message == "" {
					t.Errorf("error = %+v, want unauthenticated JSON error", body.Error)
				}
			}
		})
	}
}

func TestHTTPMiddlewareRejectsMultipleAuthorizationHeaders(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := HTTPMiddleware("secret", next)
	req := httptest.NewRequest(http.MethodGet, "/v1/check", nil)
	req.Header.Add("Authorization", "Bearer secret")
	req.Header.Add("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 for multiple Authorization headers", rec.Code)
	}
}

func TestGRPCInterceptor(t *testing.T) {
	interceptor := UnaryInterceptor("secret")
	info := &grpc.UnaryServerInfo{FullMethod: "/ratelimitd.v1.RateLimitService/Check"}
	handler := func(context.Context, any) (any, error) {
		return "passed", nil
	}

	if _, err := interceptor(context.Background(), nil, info, handler); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("missing authorization status = %s, want %s", status.Code(err), codes.Unauthenticated)
	}

	validCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer secret"))
	if got, err := interceptor(validCtx, nil, info, handler); err != nil || got != "passed" {
		t.Fatalf("authorized interceptor result = %v, %v; want passed, nil", got, err)
	}

	multipleCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"authorization", "Bearer secret",
		"authorization", "Bearer secret",
	))
	if _, err := interceptor(multipleCtx, nil, info, handler); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("multiple authorization values status = %s, want %s", status.Code(err), codes.Unauthenticated)
	}

	healthInfo := &grpc.UnaryServerInfo{FullMethod: "/grpc.health.v1.Health/Check"}
	if got, err := interceptor(context.Background(), nil, healthInfo, handler); err != nil || got != "passed" {
		t.Fatalf("health interceptor result = %v, %v; want passed, nil", got, err)
	}

	reflectionInfo := &grpc.UnaryServerInfo{FullMethod: "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo"}
	if got, err := interceptor(context.Background(), nil, reflectionInfo, handler); err != nil || got != "passed" {
		t.Fatalf("reflection interceptor result = %v, %v; want passed, nil", got, err)
	}
}
