package ratelimit

import (
	"encoding/binary"
	"fmt"
	"time"
)

// Algorithm identifies a rate-limiting algorithm.
type Algorithm string

const (
	// TokenBucket implements a continuous-refill token bucket.
	TokenBucket Algorithm = "token_bucket"
	// GCRA implements the Generic Cell Rate Algorithm.
	GCRA Algorithm = "gcra"
	// SlidingWindow implements an exact sliding-window timestamp log.
	SlidingWindow Algorithm = "sliding_window_log"
)

// MaxKeyLen is the maximum allowed byte length for a rate-limit key.
const MaxKeyLen = 256

// MaxSlidingWindowRate is the maximum allowed Rate for SlidingWindow because
// memory usage is O(Rate) per key.
const MaxSlidingWindowRate = 10_000

// MaxPeriod is the maximum allowed Period for a Limit (365 days), preventing
// integer overflow in microsecond interval calculations.
const MaxPeriod = 365 * 24 * time.Hour

// MaxResetMicros is the maximum allowed EffectiveBurst * EmissionInterval in
// microseconds (2^52 µs ≈ 142 years). Bounding B*T here prevents time.Duration
// nanosecond overflow and keeps IEEE-754 / Lua 5.1 doubles integer-exact.
const MaxResetMicros = 1 << 52

// Limit defines a rate-limit policy: at most Rate units per Period, with up to
// Burst units permitted at once.
type Limit struct {
	Algorithm Algorithm
	Rate      int64
	Period    time.Duration
	Burst     int64
}

// ParseAlgorithm parses an algorithm name into an Algorithm value.
func ParseAlgorithm(s string) (Algorithm, error) {
	switch Algorithm(s) {
	case TokenBucket:
		return TokenBucket, nil
	case GCRA:
		return GCRA, nil
	case SlidingWindow:
		return SlidingWindow, nil
	default:
		return "", fmt.Errorf("%w: unknown algorithm %q", ErrInvalidLimit, s)
	}
}

// ValidateKey checks that key is non-empty and at most MaxKeyLen bytes.
func ValidateKey(key string) error {
	if key == "" {
		return fmt.Errorf("%w: key must not be empty", ErrInvalidKey)
	}
	if len(key) > MaxKeyLen {
		return fmt.Errorf("%w: key length %d exceeds max %d", ErrInvalidKey, len(key), MaxKeyLen)
	}
	return nil
}

// Validate checks that all fields of l are within valid bounds.
func (l Limit) Validate() error {
	if l.Rate <= 0 {
		return fmt.Errorf("%w: rate %d must be > 0", ErrInvalidLimit, l.Rate)
	}
	if l.Period < time.Millisecond {
		return fmt.Errorf("%w: period %s must be >= 1ms", ErrInvalidLimit, l.Period)
	}
	if l.Period > MaxPeriod {
		return fmt.Errorf("%w: period %s exceeds max %s", ErrInvalidLimit, l.Period, MaxPeriod)
	}
	if l.Burst < 0 {
		return fmt.Errorf("%w: burst %d must be >= 0", ErrInvalidLimit, l.Burst)
	}

	switch l.Algorithm {
	case TokenBucket, GCRA:
		if l.Algorithm == GCRA && l.Rate > l.Period.Microseconds() {
			return fmt.Errorf("%w: gcra rate %d exceeds period %dµs", ErrInvalidLimit, l.Rate, l.Period.Microseconds())
		}
		// Bound B*T <= 2^52 µs so nanosecond durations never overflow int64 and
		// float64/Lua 5.1 doubles remain integer-exact.
		t := l.EmissionInterval()
		if l.EffectiveBurst() > MaxResetMicros/t {
			return fmt.Errorf("%w: burst %d * interval %dµs exceeds max %dµs", ErrInvalidLimit, l.EffectiveBurst(), t, MaxResetMicros)
		}
	case SlidingWindow:
		if l.Burst != 0 && l.Burst != l.Rate {
			return fmt.Errorf("%w: sliding_window_log burst (%d) must be 0 or equal rate (%d)", ErrInvalidLimit, l.Burst, l.Rate)
		}
		if l.Rate > MaxSlidingWindowRate {
			return fmt.Errorf("%w: sliding_window_log rate %d exceeds max %d", ErrInvalidLimit, l.Rate, MaxSlidingWindowRate)
		}
	default:
		return fmt.Errorf("%w: unknown algorithm %q", ErrInvalidLimit, l.Algorithm)
	}
	return nil
}

// EffectiveBurst returns Burst if positive, or Rate when Burst is 0.
func (l Limit) EffectiveBurst() int64 {
	if l.Burst == 0 {
		return l.Rate
	}
	return l.Burst
}

// Capacity returns the maximum burst/request capacity of the limit:
// EffectiveBurst for TokenBucket and GCRA, or Rate for SlidingWindow.
func (l Limit) Capacity() int64 {
	if l.Algorithm == SlidingWindow {
		return l.Rate
	}
	return l.EffectiveBurst()
}

// EmissionInterval returns the emission interval T in microseconds as
// ceil(Period.Microseconds() / Rate), with a minimum of 1.
func (l Limit) EmissionInterval() int64 {
	p := l.Period.Microseconds()
	if l.Rate <= 0 || p <= 0 || l.Rate >= p {
		return 1
	}
	return (p + l.Rate - 1) / l.Rate
}

// ValidateCost checks that cost is between 1 and the limit's Capacity inclusive.
func (l Limit) ValidateCost(cost int64) error {
	capacity := l.Capacity()
	if cost < 1 || cost > capacity {
		return fmt.Errorf("%w: cost %d must be in [1, %d]", ErrInvalidCost, cost, capacity)
	}
	return nil
}

// LimitHash returns an FNV-64a hash of (Rate, Period_µs, EffectiveBurst()).
// Both memory and Redis backends use it so Burst 0 and Burst == Rate share state
// while policy changes start fresh state.
func LimitHash(l Limit) uint64 {
	const (
		fnvOffset64 = 14695981039346656037
		fnvPrime64  = 1099511628211
	)
	var buf [24]byte
	binary.LittleEndian.PutUint64(buf[0:8], uint64(l.Rate))                   //nolint:gosec // validated Rate > 0
	binary.LittleEndian.PutUint64(buf[8:16], uint64(l.Period.Microseconds())) //nolint:gosec // validated Period >= 1ms
	binary.LittleEndian.PutUint64(buf[16:24], uint64(l.EffectiveBurst()))     //nolint:gosec // validated burst > 0
	h := uint64(fnvOffset64)
	for _, b := range buf {
		h ^= uint64(b)
		h *= fnvPrime64
	}
	return h
}
