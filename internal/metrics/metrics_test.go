package metrics

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestDecisionCounter(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := New(reg)

	m.ObserveDecision("api-default", ratelimit.GCRA, "allowed")
	m.ObserveDecision("api-default", ratelimit.GCRA, "allowed")
	m.ObserveDecision("api-default", ratelimit.GCRA, "denied")

	if got := testutil.ToFloat64(m.decisions.WithLabelValues("api-default", "gcra", "allowed")); got != 2 {
		t.Fatalf("allowed count = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.decisions.WithLabelValues("api-default", "gcra", "denied")); got != 1 {
		t.Fatalf("denied count = %v, want 1", got)
	}
}

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "i/o timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

var _ net.Error = timeoutNetErr{}

func TestBackendErrorKinds(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantKind string
	}{
		{
			name:     "context deadline exceeded",
			err:      fmt.Errorf("%w: %w", ratelimit.ErrBackend, context.DeadlineExceeded),
			wantKind: "timeout",
		},
		{
			name:     "net timeout",
			err:      fmt.Errorf("%w: %w", ratelimit.ErrBackend, timeoutNetErr{}),
			wantKind: "timeout",
		},
		{
			name:     "capacity",
			err:      fmt.Errorf("%w: max keys reached", ratelimit.ErrCapacity),
			wantKind: "capacity",
		},
		{
			name:     "other backend error",
			err:      fmt.Errorf("%w: connection refused", ratelimit.ErrBackend),
			wantKind: "error",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			m := New(reg)

			m.ObserveBackend("redis", ratelimit.TokenBucket, time.Millisecond, tc.err)
			if got := testutil.ToFloat64(m.backendErrors.WithLabelValues("redis", tc.wantKind)); got != 1 {
				t.Fatalf("kind %q count = %v, want 1", tc.wantKind, got)
			}
		})
	}

	t.Run("nil error does not increment errors", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		m := New(reg)
		m.ObserveBackend("memory", ratelimit.GCRA, time.Microsecond, nil)
		for _, kind := range []string{"timeout", "capacity", "error"} {
			if got := testutil.ToFloat64(m.backendErrors.WithLabelValues("memory", kind)); got != 0 {
				t.Fatalf("kind %q count = %v, want 0", kind, got)
			}
		}
	})
}

func TestNilMetricsIsNoop(t *testing.T) {
	var m *Metrics
	m.SetMemoryKeysFunc(func() int { return 5 })
	m.ObserveDecision("p", ratelimit.GCRA, "allowed")
	m.ObserveBackend("memory", ratelimit.GCRA, time.Millisecond, errors.New("boom"))
	m.ObserveRequest("http", "200", time.Millisecond)

	rec := httptest.NewRecorder()
	m.Handler(nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("nil gatherer handler status = %d, want 404", rec.Code)
	}
}

func TestMetricsEndpointExposesNames(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := New(reg)
	m.SetMemoryKeysFunc(func() int { return 7 })
	m.ObserveDecision("api-default", ratelimit.GCRA, "allowed")
	m.ObserveBackend("redis", ratelimit.GCRA, 2*time.Millisecond, ratelimit.ErrBackend)
	m.ObserveRequest("http", "200", 3*time.Millisecond)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	m.Handler(reg).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	body := rec.Body.String()
	wantNames := []string{
		"ratelimitd_decisions_total",
		"ratelimitd_backend_duration_seconds",
		"ratelimitd_backend_errors_total",
		"ratelimitd_request_duration_seconds",
		"ratelimitd_memory_keys",
	}
	for _, name := range wantNames {
		if !strings.Contains(body, name) {
			t.Errorf("missing metric %q in /metrics output:\n%s", name, body)
		}
	}
	if !strings.Contains(body, "ratelimitd_memory_keys 7") {
		t.Errorf("expected ratelimitd_memory_keys 7 in output:\n%s", body)
	}
	if strings.Contains(body, "key=") {
		t.Errorf("metrics must never include a key label:\n%s", body)
	}
}
