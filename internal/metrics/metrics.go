// Package metrics defines Prometheus collectors for ratelimitd decisions,
// backend latency/errors, request latency, and in-memory key count.
package metrics

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds the Prometheus collectors for ratelimitd. A nil *Metrics is
// safe to call; all Observe methods are no-ops.
type Metrics struct {
	decisions       *prometheus.CounterVec
	backendDuration *prometheus.HistogramVec
	backendErrors   *prometheus.CounterVec
	requestDuration *prometheus.HistogramVec
	memKeysFn       atomic.Pointer[func() int]
}

// New constructs and registers all ratelimitd Prometheus collectors on reg.
func New(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		decisions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ratelimitd_decisions_total",
			Help: "Total rate-limit decisions by policy, algorithm, and result.",
		}, []string{"policy", "algorithm", "result"}),
		backendDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "ratelimitd_backend_duration_seconds",
			Help:    "Duration of rate-limit backend calls in seconds.",
			Buckets: []float64{0.00005, 0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1},
		}, []string{"backend", "algorithm"}),
		backendErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ratelimitd_backend_errors_total",
			Help: "Total rate-limit backend errors by backend and error kind.",
		}, []string{"backend", "kind"}),
		requestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "ratelimitd_request_duration_seconds",
			Help:    "Duration of incoming HTTP and gRPC requests in seconds.",
			Buckets: []float64{0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0},
		}, []string{"transport", "code"}),
	}

	if reg != nil {
		memKeys := prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "ratelimitd_memory_keys",
			Help: "Current number of keys stored in the in-memory backend.",
		}, func() float64 {
			fn := m.memKeysFn.Load()
			if fn == nil || *fn == nil {
				return 0
			}
			return float64((*fn)())
		})
		reg.MustRegister(m.decisions, m.backendDuration, m.backendErrors, m.requestDuration, memKeys)
	}

	return m
}

// SetMemoryKeysFunc sets the callback used to report ratelimitd_memory_keys.
func (m *Metrics) SetMemoryKeysFunc(fn func() int) {
	if m == nil {
		return
	}
	if fn == nil {
		m.memKeysFn.Store(nil)
		return
	}
	m.memKeysFn.Store(&fn)
}

// ObserveDecision increments ratelimitd_decisions_total.
func (m *Metrics) ObserveDecision(policy string, alg ratelimit.Algorithm, result string) {
	if m == nil {
		return
	}
	m.decisions.WithLabelValues(policy, string(alg), result).Inc()
}

// ObserveBackend records backend call duration and, if err != nil, increments
// ratelimitd_backend_errors_total with kind timeout, capacity, or error.
func (m *Metrics) ObserveBackend(backend string, alg ratelimit.Algorithm, d time.Duration, err error) {
	if m == nil {
		return
	}
	m.backendDuration.WithLabelValues(backend, string(alg)).Observe(d.Seconds())
	if err != nil {
		m.backendErrors.WithLabelValues(backend, errorKind(err)).Inc()
	}
}

// ObserveRequest records transport request duration and status code.
func (m *Metrics) ObserveRequest(transport, code string, d time.Duration) {
	if m == nil {
		return
	}
	m.requestDuration.WithLabelValues(transport, code).Observe(d.Seconds())
}

// Handler returns an HTTP handler exposing g in Prometheus text format.
func (m *Metrics) Handler(g prometheus.Gatherer) http.Handler {
	if g == nil {
		return http.NotFoundHandler()
	}
	return promhttp.HandlerFor(g, promhttp.HandlerOpts{})
}

func errorKind(err error) string {
	switch {
	case errors.Is(err, ratelimit.ErrCapacity):
		return "capacity"
	case isTimeout(err):
		return "timeout"
	default:
		return "error"
	}
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
