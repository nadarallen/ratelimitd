package ratelimit

import "context"

// Limiter enforces rate limits against a backing store.
type Limiter interface {
	// Allow atomically checks and, if allowed, consumes cost units for key.
	// cost must be >= 1 and <= the limit's capacity, otherwise ErrInvalidCost.
	Allow(ctx context.Context, key string, limit Limit, cost int64) (Decision, error)
	// Close releases resources held by the limiter.
	Close() error
}
