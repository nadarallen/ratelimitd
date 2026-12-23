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

	"github.com/nadarallen/ratelimitd/ratelimit"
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
}

// NewChecker creates a Checker for policies using l.
func NewChecker(policies map[string]ratelimit.Limit, l ratelimit.Limiter, failOpen bool) *Checker {
	return &Checker{
		policies: maps.Clone(policies),
		limiter:  l,
		failOpen: failOpen,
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
	dec, err := c.limiter.Allow(ctx, storeKey, limit, cost)
	if err != nil {
		if errors.Is(err, ratelimit.ErrInvalidKey) ||
			errors.Is(err, ratelimit.ErrInvalidCost) ||
			errors.Is(err, ratelimit.ErrInvalidLimit) {
			return CheckResult{}, err
		}
		if c.failOpen {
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

	return CheckResult{Decision: dec}, nil
}
