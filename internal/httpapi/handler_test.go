package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/clock"
	"github.com/nadarallen/ratelimitd/internal/metrics"
	"github.com/nadarallen/ratelimitd/internal/service"
	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/nadarallen/ratelimitd/ratelimit/memory"
	"github.com/prometheus/client_golang/prometheus"
)

type stubLimiter struct {
	dec      ratelimit.Decision
	err      error
	panicVal any
}

func (s *stubLimiter) Allow(_ context.Context, _ string, _ ratelimit.Limit, _ int64) (ratelimit.Decision, error) {
	if s.panicVal != nil {
		panic(s.panicVal)
	}
	return s.dec, s.err
}

func (s *stubLimiter) Close() error { return nil }

func defaultPolicies() map[string]ratelimit.Limit {
	return map[string]ratelimit.Limit{
		"api-default": {
			Algorithm: ratelimit.GCRA,
			Rate:      10,
			Period:    time.Second,
			Burst:     20,
		},
	}
}

func TestCheckAllowed(t *testing.T) {
	stub := &stubLimiter{
		dec: ratelimit.Decision{
			Allowed:    true,
			Limit:      20,
			Remaining:  19,
			RetryAfter: 0,
			ResetAfter: 1200 * time.Millisecond,
		},
	}
	h := NewHandler(service.NewChecker(defaultPolicies(), stub, true, nil), nil, Options{})

	req := httptest.NewRequest(http.MethodPost, "/v1/check", strings.NewReader(`{"policy":"api-default","key":"user:42","cost":1}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	golden, err := os.ReadFile(filepath.Join("testdata", "check_allowed.golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	if rec.Body.String() != string(golden) {
		t.Fatalf("body = %q, want %q", rec.Body.String(), string(golden))
	}

	if got := rec.Header().Get("RateLimit-Limit"); got != "20" {
		t.Errorf("RateLimit-Limit = %q, want 20", got)
	}
	if got := rec.Header().Get("RateLimit-Remaining"); got != "19" {
		t.Errorf("RateLimit-Remaining = %q, want 19", got)
	}
	if got := rec.Header().Get("RateLimit-Reset"); got != "2" {
		t.Errorf("RateLimit-Reset = %q, want 2", got)
	}
	if got := rec.Header().Get("Retry-After"); got != "" {
		t.Errorf("Retry-After = %q, want empty", got)
	}
}

func TestRequestLogOmitsKeyAtInfo(t *testing.T) {
	const key = "user:key-for-log-test"

	makeRequest := func(logger *slog.Logger) string {
		t.Helper()
		stub := &stubLimiter{
			dec: ratelimit.Decision{Allowed: true, Limit: 20, Remaining: 19},
		}
		h := NewHandler(service.NewChecker(defaultPolicies(), stub, true, nil), nil, Options{Logger: logger})
		req := httptest.NewRequest(http.MethodPost, "/v1/check",
			strings.NewReader(`{"policy":"api-default","key":"`+key+`","cost":1}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		return rec.Body.String()
	}

	var infoBuf bytes.Buffer
	infoLogger := slog.New(slog.NewJSONHandler(&infoBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	_ = makeRequest(infoLogger)
	if strings.Contains(infoBuf.String(), key) {
		t.Fatalf("info log contains request key: %s", infoBuf.String())
	}

	var debugBuf bytes.Buffer
	debugLogger := slog.New(slog.NewJSONHandler(&debugBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	_ = makeRequest(debugLogger)
	line := debugBuf.String()
	for _, want := range []string{
		`"policy":"api-default"`,
		`"status":200`,
		`"latency":`,
		`"key":"` + key + `"`,
	} {
		if !strings.Contains(line, want) {
			t.Errorf("debug request log missing %q: %s", want, line)
		}
	}
}

func TestCheckDenied(t *testing.T) {
	stub := &stubLimiter{
		dec: ratelimit.Decision{
			Allowed:    false,
			Limit:      20,
			Remaining:  0,
			RetryAfter: 600 * time.Millisecond,
			ResetAfter: 12 * time.Second,
		},
	}
	h := NewHandler(service.NewChecker(defaultPolicies(), stub, true, nil), nil, Options{})

	req := httptest.NewRequest(http.MethodPost, "/v1/check", strings.NewReader(`{"policy":"api-default","key":"user:42","cost":1}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	golden, err := os.ReadFile(filepath.Join("testdata", "check_denied.golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	if rec.Body.String() != string(golden) {
		t.Fatalf("body = %q, want %q", rec.Body.String(), string(golden))
	}

	if got := rec.Header().Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After = %q, want 1", got)
	}
	if got := rec.Header().Get("RateLimit-Reset"); got != "12" {
		t.Errorf("RateLimit-Reset = %q, want 12", got)
	}
}

func TestCheckErrors(t *testing.T) {
	clk := clock.NewFake(time.Unix(1_700_000_000, 0))
	mem := memory.New(memory.Options{Clock: clk, SweepInterval: -1})
	t.Cleanup(func() { _ = mem.Close() })

	failClosedChecker := service.NewChecker(defaultPolicies(), &stubLimiter{err: ratelimit.ErrBackend}, false, nil)
	memChecker := service.NewChecker(defaultPolicies(), mem, true, nil)

	oversized := `{"policy":"api-default","key":"` + strings.Repeat("a", 5<<10) + `"}`

	tests := []struct {
		name        string
		checker     *service.Checker
		method      string
		contentType string
		body        string
		wantStatus  int
		wantCode    string
	}{
		{
			name:        "bad JSON",
			checker:     memChecker,
			method:      http.MethodPost,
			contentType: "application/json",
			body:        `{"policy":`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    "invalid_argument",
		},
		{
			name:        "invalid UTF-8 key",
			checker:     memChecker,
			method:      http.MethodPost,
			contentType: "application/json",
			body:        "{\"policy\":\"api-default\",\"key\":\"\xff\"}",
			wantStatus:  http.StatusBadRequest,
			wantCode:    "invalid_argument",
		},
		{
			name:        "escaped lone surrogate key",
			checker:     memChecker,
			method:      http.MethodPost,
			contentType: "application/json",
			body:        `{"policy":"api-default","key":"\ud800"}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    "invalid_argument",
		},
		{
			name:        "unknown field",
			checker:     memChecker,
			method:      http.MethodPost,
			contentType: "application/json",
			body:        `{"policy":"api-default","key":"u1","extra":true}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    "invalid_argument",
		},
		{
			name:        "trailing JSON",
			checker:     memChecker,
			method:      http.MethodPost,
			contentType: "application/json",
			body:        `{"policy":"api-default","key":"u1"}{"extra":1}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    "invalid_argument",
		},
		{
			name:        "empty key",
			checker:     memChecker,
			method:      http.MethodPost,
			contentType: "application/json",
			body:        `{"policy":"api-default","key":""}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    "invalid_argument",
		},
		{
			name:        "cost -1",
			checker:     memChecker,
			method:      http.MethodPost,
			contentType: "application/json",
			body:        `{"policy":"api-default","key":"u1","cost":-1}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    "invalid_argument",
		},
		{
			name:        "cost above capacity",
			checker:     memChecker,
			method:      http.MethodPost,
			contentType: "application/json",
			body:        `{"policy":"api-default","key":"u1","cost":21}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    "invalid_argument",
		},
		{
			name:        "unknown policy",
			checker:     memChecker,
			method:      http.MethodPost,
			contentType: "application/json",
			body:        `{"policy":"missing","key":"u1"}`,
			wantStatus:  http.StatusNotFound,
			wantCode:    "not_found",
		},
		{
			name:        "GET method",
			checker:     memChecker,
			method:      http.MethodGet,
			contentType: "application/json",
			body:        "",
			wantStatus:  http.StatusMethodNotAllowed,
			wantCode:    "method_not_allowed",
		},
		{
			name:        "wrong content type",
			checker:     memChecker,
			method:      http.MethodPost,
			contentType: "text/plain",
			body:        `{"policy":"api-default","key":"u1"}`,
			wantStatus:  http.StatusUnsupportedMediaType,
			wantCode:    "unsupported_media_type",
		},
		{
			name:        "5 KiB body",
			checker:     memChecker,
			method:      http.MethodPost,
			contentType: "application/json",
			body:        oversized,
			wantStatus:  http.StatusRequestEntityTooLarge,
			wantCode:    "payload_too_large",
		},
		{
			name:        "fail-closed backend",
			checker:     failClosedChecker,
			method:      http.MethodPost,
			contentType: "application/json",
			body:        `{"policy":"api-default","key":"u1"}`,
			wantStatus:  http.StatusServiceUnavailable,
			wantCode:    "unavailable",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHandler(tc.checker, nil, Options{})
			req := httptest.NewRequest(tc.method, "/v1/check", strings.NewReader(tc.body))
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}

			var eb errorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &eb); err != nil {
				t.Fatalf("decode error JSON %q: %v", rec.Body.String(), err)
			}
			if eb.Error.Code != tc.wantCode {
				t.Fatalf("error.code = %q, want %q", eb.Error.Code, tc.wantCode)
			}
			if eb.Error.Message == "" {
				t.Fatal("error.message must not be empty")
			}
		})
	}
}

func TestHealthz(t *testing.T) {
	h := NewHandler(service.NewChecker(defaultPolicies(), &stubLimiter{}, true, nil), nil, Options{})
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

func TestReadyz(t *testing.T) {
	t.Run("healthy", func(t *testing.T) {
		h := NewHandler(
			service.NewChecker(defaultPolicies(), &stubLimiter{}, true, nil),
			func(context.Context) error { return nil },
			Options{},
		)
		req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
	})

	t.Run("unhealthy", func(t *testing.T) {
		h := NewHandler(
			service.NewChecker(defaultPolicies(), &stubLimiter{}, true, nil),
			func(context.Context) error { return errors.New("redis down") },
			Options{},
		)
		req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		var sawDeadline bool
		h := NewHandler(
			service.NewChecker(defaultPolicies(), &stubLimiter{}, true, nil),
			func(ctx context.Context) error {
				_, sawDeadline = ctx.Deadline()
				<-ctx.Done()
				return ctx.Err()
			},
			Options{},
		)
		req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if !sawDeadline {
			t.Fatal("readyz did not pass a deadline context")
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
	})
}

func TestCheckSubMillisecondCeiling(t *testing.T) {
	stub := &stubLimiter{
		dec: ratelimit.Decision{
			Allowed:    false,
			Limit:      20,
			Remaining:  0,
			RetryAfter: 100 * time.Microsecond,
			ResetAfter: 1200 * time.Microsecond,
		},
	}
	h := NewHandler(service.NewChecker(defaultPolicies(), stub, true, nil), nil, Options{})

	req := httptest.NewRequest(http.MethodPost, "/v1/check", strings.NewReader(`{"policy":"api-default","key":"u1","cost":1}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var got checkResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.RetryAfterMs != 1 {
		t.Errorf("retry_after_ms = %d, want 1", got.RetryAfterMs)
	}
	if got.ResetAfterMs != 2 {
		t.Errorf("reset_after_ms = %d, want 2", got.ResetAfterMs)
	}
}

func TestPanicRecovered(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	stub := &stubLimiter{panicVal: "secret-client-key-in-panic"}
	h := NewHandler(service.NewChecker(defaultPolicies(), stub, true, nil), nil, Options{Logger: logger})

	// First request panics -> 500 JSON.
	req := httptest.NewRequest(http.MethodPost, "/v1/check", strings.NewReader(`{"policy":"api-default","key":"u1"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	var eb errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &eb); err != nil {
		t.Fatalf("decode error JSON: %v", err)
	}
	if eb.Error.Code != "internal" {
		t.Fatalf("error.code = %q, want internal", eb.Error.Code)
	}
	if strings.Contains(logBuf.String(), "secret-client-key-in-panic") {
		t.Fatalf("panic log must not include panic value, got %s", logBuf.String())
	}

	// Clear panic and verify server continues serving requests.
	stub.panicVal = nil
	stub.dec = ratelimit.Decision{Allowed: true, Limit: 20, Remaining: 19}

	req2 := httptest.NewRequest(http.MethodPost, "/v1/check", strings.NewReader(`{"policy":"api-default","key":"u1"}`))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)

	if rec2.Code != http.StatusOK {
		t.Fatalf("second request status = %d, want 200", rec2.Code)
	}
}

func TestPanicErrAbortHandlerRepanicked(t *testing.T) {
	stub := &stubLimiter{panicVal: http.ErrAbortHandler}
	h := NewHandler(service.NewChecker(defaultPolicies(), stub, true, nil), nil, Options{
		Logger: slog.New(slog.NewJSONHandler(io.Discard, nil)),
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/check", strings.NewReader(`{"policy":"api-default","key":"u1"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	defer func() {
		r := recover()
		err, ok := r.(error)
		if !ok || !errors.Is(err, http.ErrAbortHandler) {
			t.Fatalf("recovered = %v, want http.ErrAbortHandler", r)
		}
	}()
	h.ServeHTTP(rec, req)
	t.Fatal("expected http.ErrAbortHandler panic to propagate")
}

func TestKey256BytesAccepted(t *testing.T) {
	m := memory.New(memory.Options{SweepInterval: -1})
	t.Cleanup(func() { _ = m.Close() })
	h := NewHandler(service.NewChecker(defaultPolicies(), m, true, nil), nil, Options{})
	req := httptest.NewRequest(http.MethodPost, "/v1/check",
		strings.NewReader(`{"policy":"api-default","key":"`+strings.Repeat("a", 256)+`"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHTTPMetricsRecordedAndScraped(t *testing.T) {
	reg := prometheus.NewRegistry()
	obs := metrics.New(reg)
	m := memory.New(memory.Options{SweepInterval: -1})
	t.Cleanup(func() { _ = m.Close() })
	obs.SetMemoryKeysFunc(m.Len)

	h := NewHandler(service.NewChecker(defaultPolicies(), m, true, obs), nil, Options{
		Metrics:  obs.Handler(reg),
		Observer: obs,
	})

	checkReq := httptest.NewRequest(http.MethodPost, "/v1/check", strings.NewReader(`{"policy":"api-default","key":"u1"}`))
	checkReq.Header.Set("Content-Type", "application/json")
	checkRec := httptest.NewRecorder()
	h.ServeHTTP(checkRec, checkReq)
	if checkRec.Code != http.StatusOK {
		t.Fatalf("check status = %d, want 200", checkRec.Code)
	}

	scrapeReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	scrapeRec := httptest.NewRecorder()
	h.ServeHTTP(scrapeRec, scrapeReq)
	if scrapeRec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d, want 200", scrapeRec.Code)
	}
	body := scrapeRec.Body.String()
	for _, want := range []string{
		`ratelimitd_decisions_total{algorithm="gcra",policy="api-default",result="allowed"} 1`,
		`ratelimitd_request_duration_seconds_count{code="200",transport="http"} 1`,
		`ratelimitd_memory_keys 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in /metrics output:\n%s", want, body)
		}
	}
}

func TestOversizedRequestClosesHTTPConnection(t *testing.T) {
	reg := prometheus.NewRegistry()
	observer := metrics.New(reg)
	store := memory.New(memory.Options{SweepInterval: -1})
	t.Cleanup(func() { _ = store.Close() })
	handler := NewHandler(
		service.NewChecker(defaultPolicies(), store, false, observer),
		nil,
		Options{Observer: observer, Logger: slog.New(slog.NewJSONHandler(io.Discard, nil))},
	)
	server := httptest.NewServer(handler)
	defer server.Close()

	resp, err := server.Client().Post(server.URL+"/v1/check", "application/json",
		strings.NewReader(strings.Repeat("x", 8000)))
	if err != nil {
		t.Fatalf("POST oversized body: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
	if !resp.Close {
		t.Fatal("response connection is not marked closed")
	}
}
