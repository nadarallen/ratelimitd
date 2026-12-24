package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/internal/metrics"
	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/nadarallen/ratelimitd/ratelimit/memory"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

type stubLimiter struct {
	gotKey   string
	gotLimit ratelimit.Limit
	gotCost  int64
	dec      ratelimit.Decision
	err      error
}

func (s *stubLimiter) Allow(_ context.Context, key string, limit ratelimit.Limit, cost int64) (ratelimit.Decision, error) {
	s.gotKey = key
	s.gotLimit = limit
	s.gotCost = cost
	return s.dec, s.err
}

func (s *stubLimiter) Close() error { return nil }

func testPolicies() map[string]ratelimit.Limit {
	return map[string]ratelimit.Limit{
		"api-default": {
			Algorithm: ratelimit.GCRA,
			Rate:      10,
			Period:    time.Second,
			Burst:     20,
		},
	}
}

func TestCheckUnknownPolicy(t *testing.T) {
	c := NewChecker(testPolicies(), &stubLimiter{}, true, nil)
	_, err := c.Check(context.Background(), CheckRequest{Policy: "missing", Key: "user:1"})
	if !errors.Is(err, ErrUnknownPolicy) {
		t.Fatalf("got err=%v, want ErrUnknownPolicy", err)
	}
}

func TestCheckDefaultsCostToOne(t *testing.T) {
	stub := &stubLimiter{
		dec: ratelimit.Decision{Allowed: true, Limit: 20, Remaining: 19},
	}
	c := NewChecker(testPolicies(), stub, true, nil)
	res, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: "user:42", Cost: 0})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if stub.gotCost != 1 {
		t.Fatalf("gotCost = %d, want 1", stub.gotCost)
	}
	if !res.Allowed || res.Remaining != 19 {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestCheckNamespacesKey(t *testing.T) {
	stub := &stubLimiter{
		dec: ratelimit.Decision{Allowed: true, Limit: 20, Remaining: 19},
	}
	c := NewChecker(testPolicies(), stub, true, nil)
	_, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: "user:42", Cost: 1})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if stub.gotKey != "api-default:user:42" {
		t.Fatalf("gotKey = %q, want %q", stub.gotKey, "api-default:user:42")
	}
}

func TestCheckFailOpen(t *testing.T) {
	stub := &stubLimiter{
		err: fmt.Errorf("%w: connection refused", ratelimit.ErrBackend),
	}
	c := NewChecker(testPolicies(), stub, true, nil)
	res, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: "user:42", Cost: 1})
	if err != nil {
		t.Fatalf("expected nil error in fail-open mode, got %v", err)
	}
	if !res.Allowed || !res.Degraded || res.Remaining != -1 {
		t.Fatalf("got %+v, want Allowed=true Degraded=true Remaining=-1", res)
	}
}

func TestCheckFailClosed(t *testing.T) {
	stub := &stubLimiter{
		err: fmt.Errorf("%w: connection refused", ratelimit.ErrBackend),
	}
	c := NewChecker(testPolicies(), stub, false, nil)
	_, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: "user:42", Cost: 1})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("got err=%v, want ErrUnavailable", err)
	}
}

func TestCheckInvalidCostPassesThrough(t *testing.T) {
	stub := &stubLimiter{
		err: fmt.Errorf("%w: cost out of range", ratelimit.ErrInvalidCost),
	}
	c := NewChecker(testPolicies(), stub, true, nil)
	_, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: "user:42", Cost: -1})
	if !errors.Is(err, ratelimit.ErrInvalidCost) {
		t.Fatalf("got err=%v, want ErrInvalidCost", err)
	}
}

func TestCheckLongKeyHashed(t *testing.T) {
	stub := &stubLimiter{
		dec: ratelimit.Decision{Allowed: true, Limit: 20, Remaining: 19},
	}
	c := NewChecker(testPolicies(), stub, true, nil)

	// "api-default:" is 12 bytes, so 244-byte key hits the 256-byte cap unhashed.
	exactKey := strings.Repeat("a", ratelimit.MaxKeyLen-len("api-default:"))
	if _, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: exactKey, Cost: 1}); err != nil {
		t.Fatalf("Check exact 256-byte store key: %v", err)
	}
	if stub.gotKey != "api-default:"+exactKey {
		t.Fatalf("gotKey = %q, want unhashed prefixed key", stub.gotKey)
	}

	// 245-byte key pushes "{policy}:{key}" to 257 bytes -> hashed.
	longKey := strings.Repeat("a", ratelimit.MaxKeyLen-len("api-default:")+1)
	if _, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: longKey, Cost: 1}); err != nil {
		t.Fatalf("Check over-long store key: %v", err)
	}
	sum := sha256.Sum256([]byte(longKey))
	want := "api-default#" + hex.EncodeToString(sum[:])
	if stub.gotKey != want {
		t.Fatalf("gotKey = %q, want %q", stub.gotKey, want)
	}
}

func TestCheckLongKeysSharedPrefixSeparateBuckets(t *testing.T) {
	mem := memory.New(memory.Options{SweepInterval: -1})
	t.Cleanup(func() { _ = mem.Close() })

	policies := map[string]ratelimit.Limit{
		"api-default": {
			Algorithm: ratelimit.TokenBucket,
			Rate:      1,
			Period:    time.Minute,
			Burst:     1,
		},
	}
	c := NewChecker(policies, mem, false, nil)

	prefix := strings.Repeat("p", 200)
	key1 := prefix + strings.Repeat("a", 56)
	key2 := prefix + strings.Repeat("b", 56)

	r1, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: key1, Cost: 1})
	if err != nil || !r1.Allowed {
		t.Fatalf("first key1 check = %+v, err=%v; want allowed", r1, err)
	}
	r1Again, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: key1, Cost: 1})
	if err != nil || r1Again.Allowed {
		t.Fatalf("second key1 check = %+v, err=%v; want denied", r1Again, err)
	}
	r2, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: key2, Cost: 1})
	if err != nil || !r2.Allowed {
		t.Fatalf("first key2 check = %+v, err=%v; want allowed (separate bucket)", r2, err)
	}
}

func TestCheckRecordsMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := metrics.New(reg)

	mem := memory.New(memory.Options{SweepInterval: -1})
	t.Cleanup(func() { _ = mem.Close() })
	policies := map[string]ratelimit.Limit{
		"p1": {Algorithm: ratelimit.TokenBucket, Rate: 1, Period: time.Minute, Burst: 1},
	}

	c := NewChecker(policies, mem, true, m)
	if _, err := c.Check(context.Background(), CheckRequest{Policy: "p1", Key: "k1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Check(context.Background(), CheckRequest{Policy: "p1", Key: "k1"}); err != nil {
		t.Fatal(err)
	}
	// Invalid cost should not record a backend error.
	if _, err := c.Check(context.Background(), CheckRequest{Policy: "p1", Key: "k1", Cost: -1}); !errors.Is(err, ratelimit.ErrInvalidCost) {
		t.Fatalf("got %v, want ErrInvalidCost", err)
	}

	// Fail-open records degraded decision and backend error.
	degraded := NewChecker(policies, &stubLimiter{err: ratelimit.ErrBackend}, true, m)
	if _, err := degraded.Check(context.Background(), CheckRequest{Policy: "p1", Key: "k1"}); err != nil {
		t.Fatal(err)
	}

	want := `
		# HELP ratelimitd_decisions_total Total rate-limit decisions by policy, algorithm, and result.
		# TYPE ratelimitd_decisions_total counter
		ratelimitd_decisions_total{algorithm="token_bucket",policy="p1",result="allowed"} 1
		ratelimitd_decisions_total{algorithm="token_bucket",policy="p1",result="degraded"} 1
		ratelimitd_decisions_total{algorithm="token_bucket",policy="p1",result="denied"} 1
		# HELP ratelimitd_backend_errors_total Total rate-limit backend errors by backend and error kind.
		# TYPE ratelimitd_backend_errors_total counter
		ratelimitd_backend_errors_total{backend="custom",kind="error"} 1
	`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want),
		"ratelimitd_decisions_total", "ratelimitd_backend_errors_total"); err != nil {
		t.Fatalf("metrics mismatch: %v", err)
	}
}

func TestCallerContextDoneDoesNotRecordBackendFailure(t *testing.T) {
	tests := []struct {
		name        string
		contextFunc func(*testing.T) context.Context
	}{
		{
			name: "cancelled",
			contextFunc: func(*testing.T) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
		},
		{
			name: "expired deadline",
			contextFunc: func(t *testing.T) context.Context {
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				t.Cleanup(cancel)
				return ctx
			},
		},
	}

	for _, mode := range []struct {
		name     string
		failOpen bool
	}{{name: "fail-open", failOpen: true}, {name: "fail-closed"}} {
		for _, tc := range tests {
			t.Run(mode.name+"/"+tc.name, func(t *testing.T) {
				reg := prometheus.NewRegistry()
				m := metrics.New(reg)
				store := memory.New(memory.Options{SweepInterval: -1})
				t.Cleanup(func() { _ = store.Close() })
				c := NewChecker(testPolicies(), store, mode.failOpen, m)

				res, err := c.Check(tc.contextFunc(t), CheckRequest{Policy: "api-default", Key: "caller-done"})
				if mode.failOpen {
					if err != nil || !res.Allowed || !res.Degraded || res.Remaining != -1 {
						t.Fatalf("Check = %+v, %v; want unchanged fail-open response", res, err)
					}
				} else if !errors.Is(err, ErrUnavailable) {
					t.Fatalf("Check error = %v, want ErrUnavailable", err)
				}

				body := gatherMetricsText(t, m, reg)
				if strings.Contains(body, "ratelimitd_backend_errors_total{") {
					t.Errorf("caller cancellation recorded a backend error: %s", body)
				}
				if strings.Contains(body, `policy="api-default",result="degraded"`) {
					t.Errorf("caller cancellation recorded a degraded decision: %s", body)
				}
			})
		}
	}
}

type expiredDeadlineContext struct {
	context.Context
}

func (expiredDeadlineContext) Deadline() (time.Time, bool) {
	return time.Unix(1, 0), true
}

func (expiredDeadlineContext) Err() error { return nil }

func TestExpiredCallerDeadlineBeforeContextErrorDoesNotRecordBackendFailure(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	stub := &stubLimiter{err: fmt.Errorf("%w: %w", ratelimit.ErrBackend, context.DeadlineExceeded)}
	c := NewChecker(testPolicies(), stub, true, m)

	res, err := c.Check(expiredDeadlineContext{Context: context.Background()}, CheckRequest{
		Policy: "api-default",
		Key:    "caller-deadline",
	})
	if err != nil || !res.Allowed || !res.Degraded {
		t.Fatalf("Check = %+v, %v; want unchanged fail-open response", res, err)
	}
	body := gatherMetricsText(t, m, reg)
	if strings.Contains(body, "ratelimitd_backend_errors_total{") ||
		strings.Contains(body, `policy="api-default",result="degraded"`) {
		t.Fatalf("expired caller deadline recorded failure metrics: %s", body)
	}
}

func TestLiveCallerContextCountsLimiterTimeout(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	stub := &stubLimiter{err: fmt.Errorf("%w: %w", ratelimit.ErrBackend, context.DeadlineExceeded)}
	c := NewChecker(testPolicies(), stub, true, m)

	res, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: "backend-timeout"})
	if err != nil || !res.Allowed || !res.Degraded {
		t.Fatalf("Check = %+v, %v; want fail-open response", res, err)
	}
	body := gatherMetricsText(t, m, reg)
	if !strings.Contains(body, `ratelimitd_backend_errors_total{backend="custom",kind="timeout"} 1`) ||
		!strings.Contains(body, `ratelimitd_decisions_total{algorithm="gcra",policy="api-default",result="degraded"} 1`) {
		t.Fatalf("live caller timeout metrics missing: %s", body)
	}
}

func gatherMetricsText(t *testing.T, m *metrics.Metrics, reg *prometheus.Registry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler(reg).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d, want 200", rec.Code)
	}
	return rec.Body.String()
}
