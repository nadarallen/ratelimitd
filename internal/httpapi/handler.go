// Package httpapi implements the HTTP JSON API and health endpoints for ratelimitd.
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nadarallen/ratelimitd/internal/auth"
	"github.com/nadarallen/ratelimitd/internal/metrics"
	"github.com/nadarallen/ratelimitd/internal/service"
)

const (
	maxCheckBodyBytes = 4 << 10 // 4 KiB
	readyCheckTimeout = 200 * time.Millisecond
)

// ReadyFunc reports whether the backing store is reachable.
type ReadyFunc func(ctx context.Context) error

// Options configures the HTTP handler.
type Options struct {
	Token    string
	Metrics  http.Handler
	Observer *metrics.Metrics
	Logger   *slog.Logger
}

type handler struct {
	checker *service.Checker
	ready   ReadyFunc
}

type checkRequest struct {
	Policy string `json:"policy"`
	Key    string `json:"key"`
	Cost   int64  `json:"cost"`
}

type checkResponse struct {
	Allowed      bool  `json:"allowed"`
	Limit        int64 `json:"limit"`
	Remaining    int64 `json:"remaining"`
	RetryAfterMs int64 `json:"retry_after_ms"`
	ResetAfterMs int64 `json:"reset_after_ms"`
	Degraded     bool  `json:"degraded"`
}

// NewHandler constructs the HTTP router for /v1/check, /healthz, /readyz, and
// optional /metrics, wrapped with panic recovery. Degraded fail-open 200
// responses keep RateLimit-Remaining: -1 (unknown) and RateLimit-Reset: 0.
func NewHandler(c *service.Checker, ready ReadyFunc, opts Options) http.Handler {
	h := &handler{
		checker: c,
		ready:   ready,
	}

	mux := http.NewServeMux()
	// Register without method prefix so non-POST requests return JSON 405.
	mux.HandleFunc("/v1/check", h.handleCheck)
	mux.HandleFunc("GET /healthz", h.handleHealthz)
	mux.HandleFunc("GET /readyz", h.handleReadyz)
	if opts.Metrics != nil {
		mux.Handle("GET /metrics", opts.Metrics)
	}

	return metricsMiddleware(opts.Observer,
		auth.HTTPMiddleware(opts.Token,
			requestLogMiddleware(opts.Logger, recoverMiddleware(opts.Logger, mux))))
}

func (h *handler) handleCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}

	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "content type must be application/json")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(unwrapResponseWriter(w), r.Body, maxCheckBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds 4 KiB limit")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_argument", "malformed JSON request body")
		return
	}
	if !utf8.Valid(body) {
		writeError(w, http.StatusBadRequest, "invalid_argument", "request body must be valid UTF-8")
		return
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	var req checkRequest
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_argument", "malformed JSON request body")
		return
	}
	if fields, ok := r.Context().Value(checkLogContextKey{}).(*checkLogFields); ok {
		fields.policy = req.Policy
		fields.key = req.Key
	}

	// Reject trailing data after the single JSON object.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_argument", "request body must contain a single JSON object")
		return
	}

	// JSON escapes such as a lone "\ud800" decode to U+FFFD, so distinct
	// client keys would share one bucket. Reject them like invalid UTF-8.
	if strings.ContainsRune(req.Key, utf8.RuneError) {
		writeError(w, http.StatusBadRequest, "invalid_argument", "key must not contain U+FFFD or unpaired surrogates")
		return
	}

	res, err := h.checker.Check(r.Context(), service.CheckRequest{
		Policy: req.Policy,
		Key:    req.Key,
		Cost:   req.Cost,
	})
	if err != nil {
		status, code, msg := toHTTP(err)
		writeError(w, status, code, msg)
		return
	}

	w.Header().Set("RateLimit-Limit", strconv.FormatInt(res.Limit, 10))
	w.Header().Set("RateLimit-Remaining", strconv.FormatInt(res.Remaining, 10))
	w.Header().Set("RateLimit-Reset", strconv.FormatInt(ceilSeconds(res.ResetAfter), 10))
	if !res.Allowed {
		w.Header().Set("Retry-After", strconv.FormatInt(ceilSeconds(res.RetryAfter), 10))
	}

	writeJSON(w, http.StatusOK, checkResponse{
		Allowed:      res.Allowed,
		Limit:        res.Limit,
		Remaining:    res.Remaining,
		RetryAfterMs: ceilMillis(res.RetryAfter),
		ResetAfterMs: ceilMillis(res.ResetAfter),
		Degraded:     res.Degraded,
	})
}

func (h *handler) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok\n")
}

func (h *handler) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if h.ready != nil {
		ctx, cancel := context.WithTimeout(r.Context(), readyCheckTimeout)
		defer cancel()
		if err := h.ready(ctx); err != nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "unavailable\n")
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok\n")
}

func ceilMillis(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	us := d.Microseconds()
	if us <= 0 {
		return 1
	}
	return (us + 999) / 1000
}

func ceilSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	us := d.Microseconds()
	if us <= 0 {
		return 1
	}
	return (us + 999_999) / 1_000_000
}
