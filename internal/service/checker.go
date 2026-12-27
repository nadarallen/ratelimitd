// Package service implements rate-limit policy resolution and fail-open /
// fail-closed handling on top of a ratelimit.Limiter.
package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/nadarallen/ratelimitd/internal/metrics"
	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/nadarallen/ratelimitd/ratelimit/memory"
	"github.com/nadarallen/ratelimitd/ratelimit/redisstore"
)

var (
	// ErrUnknownPolicy indicates the requested policy name is not configured.
	ErrUnknownPolicy = errors.New("service: unknown policy")
	// ErrUnavailable indicates the backing store failed under fail-closed mode.
	ErrUnavailable = errors.New("service: backend unavailable")
)

// CheckRequest describes a single rate-limit check against a named policy.
type CheckRequest struct {
	Policy string
	Key    string
	// Cost is the number of units to consume. Zero defaults to 1.
	Cost int64
}

// CheckResult is the outcome of a Check call.
type CheckResult struct {
	ratelimit.Decision
	// Degraded is true when a backend error triggered fail-open behaviour.
	Degraded bool
}

// Checker resolves named policies and delegates rate-limit checks to a Limiter.
type Checker struct {
	policies map[string]ratelimit.Limit
	limiter  ratelimit.Limiter
	failOpen bool
	metrics  *metrics.Metrics
	backend  string
}

// NewChecker creates a Checker for policies using l. m may be nil.
func NewChecker(policies map[string]ratelimit.Limit, l ratelimit.Limiter, failOpen bool, m *metrics.Metrics) *Checker {
	return &Checker{
		policies: maps.Clone(policies),
		limiter:  l,
		failOpen: failOpen,
		metrics:  m,
		backend:  backendName(l),
	}
}

func backendName(l ratelimit.Limiter) string {
	switch l.(type) {
	case *memory.Store:
		return "memory"
	case *redisstore.Store:
		return "redis"
	default:
		return "custom"
	}
}

// Check resolves r.Policy, namespaces r.Key (using "{policy}:{key}" up to
// ratelimit.MaxKeyLen bytes and "{policy}#{sha256(key)}" beyond), and calls
// the underlying Limiter, applying fail-open or fail-closed policy on backend errors.
func (c *Checker) Check(ctx context.Context, r CheckRequest) (CheckResult, error) {
	limit, ok := c.policies[r.Policy]
	if !ok {
		return CheckResult{}, fmt.Errorf("%w: %q", ErrUnknownPolicy, r.Policy)
	}
	if err := ratelimit.ValidateKey(r.Key); err != nil {
		return CheckResult{}, err
	}

	cost := r.Cost
	if cost == 0 {
		cost = 1
	}

	storeKey := r.Policy + ":" + r.Key
	if len(storeKey) > ratelimit.MaxKeyLen {
		sum := sha256.Sum256([]byte(r.Key))
		storeKey = r.Policy + "#" + hex.EncodeToString(sum[:])
	}
	start := time.Now()
	dec, err := c.limiter.Allow(ctx, storeKey, limit, cost)
	dur := time.Since(start)
	if err != nil {
		if errors.Is(err, ratelimit.ErrInvalidKey) ||
			errors.Is(err, ratelimit.ErrInvalidCost) ||
			errors.Is(err, ratelimit.ErrInvalidLimit) {
			return CheckResult{}, err
		}
		callerDone := ctx.Err() != nil
		if !callerDone {
			if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
				callerDone = true
			}
		}
		if !callerDone {
			c.metrics.ObserveBackend(c.backend, limit.Algorithm, dur, err)
		}
		if c.failOpen {
			if !callerDone {
				c.metrics.ObserveDecision(r.Policy, limit.Algorithm, "degraded")
			}
			return CheckResult{
				Decision: ratelimit.Decision{
					Allowed:   true,
					Limit:     limit.Capacity(),
					Remaining: -1,
				},
				Degraded: true,
			}, nil
		}
		return CheckResult{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	c.metrics.ObserveBackend(c.backend, limit.Algorithm, dur, nil)
	result := "denied"
	if dec.Allowed {
		result = "allowed"
	}
	c.metrics.ObserveDecision(r.Policy, limit.Algorithm, result)
	return CheckResult{Decision: dec}, nil
}
