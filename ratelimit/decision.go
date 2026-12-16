package ratelimit

import "time"

// Decision describes the outcome of a single rate-limit check.
type Decision struct {
	// Allowed reports whether the request was permitted.
	Allowed bool
	// Limit is the effective capacity for the policy (EffectiveBurst for token
	// bucket and GCRA, Rate for sliding-window log).
	Limit int64
	// Remaining is the number of units still available immediately after this check (>= 0).
	Remaining int64
	// RetryAfter is 0 when Allowed is true; otherwise the duration until this
	// request would be allowed.
	RetryAfter time.Duration
	// ResetAfter is the duration until the key returns to full capacity.
	ResetAfter time.Duration
}
