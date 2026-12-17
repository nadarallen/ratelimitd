// Package ratelimittest provides a backend-agnostic conformance test suite
// for ratelimit.Limiter implementations.
package ratelimittest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/clock"
	"github.com/nadarallen/ratelimitd/ratelimit"
)

// Factory constructs a fresh Limiter bound to the given fake clock for one
// conformance scenario.
type Factory func(t *testing.T, clk *clock.Fake) ratelimit.Limiter

// Options configures optional hooks for running the conformance suite.
type Options struct {
	// AdvanceHook lets a backend keep external time in sync with clk.Advance
	// (for example miniredis.FastForward). May be nil.
	AdvanceHook func(d time.Duration)
	// SkipTTL skips the TTL-expiry scenario when external TTL clocks cannot be
	// advanced in sync with clk (such as real Redis integration tests).
	SkipTTL bool
}

// Run executes all conformance scenarios against limiters produced by newLimiter.
func Run(t *testing.T, newLimiter Factory, opts Options) {
	t.Helper()
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	for _, sc := range allScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			t.Helper()
			if opts.SkipTTL && sc.name == "expired_key_is_fresh" {
				t.Skip("skipping TTL-expiry scenario without external clock advance")
			}
			clk := clock.NewFake(t0)
			lim := newLimiter(t, clk)
			t.Cleanup(func() {
				if err := lim.Close(); err != nil {
					t.Errorf("limiter Close() failed: %v", err)
				}
			})

			ctx := context.Background()
			for i, st := range sc.steps {
				if st.advance > 0 {
					clk.Advance(st.advance)
					if opts.AdvanceHook != nil {
						opts.AdvanceHook(st.advance)
					}
				}

				got, err := lim.Allow(ctx, st.key, st.limit, st.cost)
				if st.wantErr != nil {
					if !errors.Is(err, st.wantErr) {
						t.Fatalf("step %d: Allow() error = %v, want errors.Is(%v)", i, err, st.wantErr)
					}
					continue
				}
				if err != nil {
					t.Fatalf("step %d: Allow() unexpected error: %v", i, err)
				}
				if got != st.want {
					t.Fatalf("step %d: Allow() = %+v, want %+v", i, got, st.want)
				}
			}
		})
	}
}
