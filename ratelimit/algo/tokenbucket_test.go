package algo

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

func TestTokenBucketFreshKeyAllowsBurst(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 5}
	var st *TokenBucketState
	now := int64(1_000_000)

	for i := range 5 {
		s, dec, _ := TokenBucket(st, now, lim, 1)
		st = &s
		if !dec.Allowed {
			t.Fatalf("request %d unexpectedly denied", i+1)
		}
		wantRem := int64(4 - i)
		if dec.Remaining != wantRem {
			t.Fatalf("request %d Remaining = %d, want %d", i+1, dec.Remaining, wantRem)
		}
		if dec.Limit != 5 {
			t.Fatalf("request %d Limit = %d, want 5", i+1, dec.Limit)
		}
		if dec.RetryAfter != 0 {
			t.Fatalf("request %d RetryAfter = %s, want 0", i+1, dec.RetryAfter)
		}
	}

	_, dec, _ := TokenBucket(st, now, lim, 1)
	if dec.Allowed {
		t.Fatal("sixth request unexpectedly allowed")
	}
	if dec.Remaining != 0 {
		t.Fatalf("sixth request Remaining = %d, want 0", dec.Remaining)
	}
}

func TestTokenBucketRetryAfter(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 1}
	now := int64(0)

	s, dec, _ := TokenBucket(nil, now, lim, 1)
	if !dec.Allowed {
		t.Fatal("first request denied")
	}

	_, dec, _ = TokenBucket(&s, now, lim, 1)
	if dec.Allowed {
		t.Fatal("second request allowed")
	}
	if dec.RetryAfter != 100*time.Millisecond {
		t.Fatalf("RetryAfter = %s, want 100ms", dec.RetryAfter)
	}
}

func TestTokenBucketRefill(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 2}
	now := int64(0)

	// Drain burst of 2.
	s, _, _ := TokenBucket(nil, now, lim, 2)

	tests := []struct {
		name          string
		advance       time.Duration
		cost          int64
		wantAllowed   bool
		wantRemaining int64
	}{
		{
			name:          "partial refill 50ms gives 0.5 token",
			advance:       50 * time.Millisecond,
			cost:          1,
			wantAllowed:   false,
			wantRemaining: 0,
		},
		{
			name:          "another 50ms reaches 1.0 token",
			advance:       50 * time.Millisecond,
			cost:          1,
			wantAllowed:   true,
			wantRemaining: 0,
		},
		{
			name:          "long idle caps refill at burst",
			advance:       10 * time.Second,
			cost:          1,
			wantAllowed:   true,
			wantRemaining: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now += tc.advance.Microseconds()
			next, dec, _ := TokenBucket(&s, now, lim, tc.cost)
			s = next
			if dec.Allowed != tc.wantAllowed {
				t.Fatalf("Allowed = %v, want %v", dec.Allowed, tc.wantAllowed)
			}
			if dec.Remaining != tc.wantRemaining {
				t.Fatalf("Remaining = %d, want %d", dec.Remaining, tc.wantRemaining)
			}
		})
	}
}

func TestTokenBucketCostGreaterThanOne(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 5}
	now := int64(0)

	// Consume 3 tokens, leaving 2.
	s, dec, _ := TokenBucket(nil, now, lim, 3)
	if !dec.Allowed || dec.Remaining != 2 {
		t.Fatalf("setup decision = %+v, want allowed with remaining 2", dec)
	}

	// Request cost 3 with 2 tokens -> denied, RetryAfter = time for 1 token = 100ms.
	next, dec, _ := TokenBucket(&s, now, lim, 3)
	if dec.Allowed {
		t.Fatal("cost 3 with 2 tokens should be denied")
	}
	if dec.RetryAfter != 100*time.Millisecond {
		t.Fatalf("RetryAfter = %s, want 100ms", dec.RetryAfter)
	}
	if next.Tokens != 2 {
		t.Fatalf("state.Tokens = %v, want 2", next.Tokens)
	}
}

func TestTokenBucketDeniedDoesNotConsume(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 2}
	now := int64(0)

	// Drain all 2 tokens.
	s, _, _ := TokenBucket(nil, now, lim, 2)

	// Advance 50ms -> refills 0.5 tokens; request cost 1 is denied, tokens remain 0.5.
	now += (50 * time.Millisecond).Microseconds()
	next, dec, _ := TokenBucket(&s, now, lim, 1)
	if dec.Allowed {
		t.Fatal("expected denial at 0.5 tokens")
	}
	if next.Tokens != 0.5 {
		t.Fatalf("Tokens = %v, want 0.5", next.Tokens)
	}
	if next.Last != now {
		t.Fatalf("Last = %d, want %d", next.Last, now)
	}
}

func TestTokenBucketClockGoesBackwards(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 5}
	now := int64(1_000_000)

	s, _, _ := TokenBucket(nil, now, lim, 3) // 2 tokens left
	next, dec, _ := TokenBucket(&s, now-500_000, lim, 1)
	if !dec.Allowed {
		t.Fatal("expected allow with 2 tokens")
	}
	if next.Tokens != 1 {
		t.Fatalf("Tokens = %v, want 1 (no gain on backward clock)", next.Tokens)
	}
	if next.Last != now {
		t.Fatalf("Last = %d, want %d (must not move backwards)", next.Last, now)
	}

	// Clock going backwards then forwards must not double-credit the elapsed interval.
	drained, _, _ := TokenBucket(nil, now, lim, 5)
	back, decBack, _ := TokenBucket(&drained, 500_000, lim, 1)
	if decBack.Allowed {
		t.Fatal("expected denial on drained bucket when clock moves backwards")
	}
	fwd, decFwd, _ := TokenBucket(&back, now, lim, 1)
	if decFwd.Allowed || fwd.Tokens != 0 {
		t.Fatalf("token gain from clock skew: allowed=%v tokens=%v, want false, 0", decFwd.Allowed, fwd.Tokens)
	}
}

func TestTokenBucketResetAfterAndTTL(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 10}
	now := int64(0)

	_, dec, ttlUs := TokenBucket(nil, now, lim, 10)
	if !dec.Allowed {
		t.Fatal("expected full-burst request to be allowed")
	}
	if dec.ResetAfter != time.Second {
		t.Fatalf("ResetAfter = %s, want 1s", dec.ResetAfter)
	}
	if ttlUs < dec.ResetAfter.Microseconds() {
		t.Fatalf("ttlUs = %d, want >= %d", ttlUs, dec.ResetAfter.Microseconds())
	}
}

func TestTokenBucketMaxValidResetAfterDoesNotOverflow(t *testing.T) {
	lim := ratelimit.Limit{
		Algorithm: ratelimit.TokenBucket,
		Rate:      1,
		Period:    ratelimit.MaxPeriod,
		Burst:     142,
	}
	if err := lim.Validate(); err != nil {
		t.Fatalf("Validate() unexpected error: %v", err)
	}

	_, dec, _ := TokenBucket(nil, 1_000_000, lim, 142)
	if !dec.Allowed {
		t.Fatal("expected full burst drain to be allowed")
	}
	if dec.ResetAfter <= 0 {
		t.Fatalf("ResetAfter = %s, want > 0 (must not overflow)", dec.ResetAfter)
	}
}

func TestTokenBucketRetryAfterIsSufficient(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99)) //nolint:gosec // deterministic PRNG for rounding regression test

	for range 200_000 {
		rate := rng.Int64N(10_000) + 1
		periodMs := rng.Int64N(60_000) + 1
		burst := rng.Int64N(100) + 1
		lim := ratelimit.Limit{
			Algorithm: ratelimit.TokenBucket,
			Rate:      rate,
			Period:    time.Duration(periodMs) * time.Millisecond,
			Burst:     burst,
		}

		now := int64(1_000_000)
		// Drain and partially refill to produce fractional tokens.
		s, _, _ := TokenBucket(nil, now, lim, burst)
		now += rng.Int64N(lim.Period.Microseconds()) + 1
		cost := rng.Int64N(burst) + 1
		s2, dec, _ := TokenBucket(&s, now, lim, cost)
		if !dec.Allowed {
			_, retryDec, _ := TokenBucket(&s2, now+dec.RetryAfter.Microseconds(), lim, cost)
			if !retryDec.Allowed {
				t.Fatalf("denied at now+RetryAfter for rate=%d period=%s burst=%d cost=%d retry=%s tokens=%.17g",
					rate, lim.Period, burst, cost, dec.RetryAfter, s2.Tokens)
			}
		}
		// Verify ResetAfter restores full capacity.
		if dec.ResetAfter > 0 {
			_, resetDec, _ := TokenBucket(&s2, now+dec.ResetAfter.Microseconds(), lim, burst)
			if !resetDec.Allowed {
				t.Fatalf("full burst denied at now+ResetAfter for rate=%d period=%s burst=%d reset=%s tokens=%.17g",
					rate, lim.Period, burst, dec.ResetAfter, s2.Tokens)
			}
		}
	}
}
