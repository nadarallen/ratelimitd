package algo

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

func TestGCRAFreshKeyAllowsBurst(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 5}
	var st *GCRAState
	now := int64(1_000_000)

	for i := range 5 {
		s, dec, _ := GCRA(st, now, lim, 1)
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

	_, dec, _ := GCRA(st, now, lim, 1)
	if dec.Allowed {
		t.Fatal("sixth request unexpectedly allowed")
	}
	if dec.RetryAfter != 100*time.Millisecond {
		t.Fatalf("sixth request RetryAfter = %s, want 100ms", dec.RetryAfter)
	}
}

func TestGCRASteadyRate(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 5}
	intervalUs := lim.EmissionInterval() // 100_000 us
	now := int64(0)

	// Drain burst.
	s, _, _ := GCRA(nil, now, lim, 5)

	// One request every T is always allowed.
	for i := range 20 {
		now += intervalUs
		next, dec, _ := GCRA(&s, now, lim, 1)
		s = next
		if !dec.Allowed {
			t.Fatalf("steady request %d at interval T denied", i+1)
		}
	}

	// Reset and drain burst again; one every T-1us is eventually denied.
	now = 0
	s, _, _ = GCRA(nil, now, lim, 5)
	denied := false
	for range 20 {
		now += intervalUs - 1
		next, dec, _ := GCRA(&s, now, lim, 1)
		s = next
		if !dec.Allowed {
			denied = true
			break
		}
	}
	if !denied {
		t.Fatal("expected request every T-1us to eventually be denied")
	}
}

func TestGCRARetryAfterIsExact(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 3}
	now := int64(500_000)

	// Drain burst and add partial delay.
	s, _, _ := GCRA(nil, now, lim, 3)
	now += 25_000 // 25ms later, still denied for cost 1 (need 75ms more)
	s, dec, _ := GCRA(&s, now, lim, 1)
	if dec.Allowed {
		t.Fatal("expected denial at +25ms")
	}

	// Advancing by RetryAfter - 1us must still fail.
	_, decFail, _ := GCRA(&s, now+dec.RetryAfter.Microseconds()-1, lim, 1)
	if decFail.Allowed {
		t.Fatalf("expected denial at RetryAfter-1us (%s)", dec.RetryAfter-time.Microsecond)
	}

	// Advancing by exact RetryAfter must succeed.
	_, decOK, _ := GCRA(&s, now+dec.RetryAfter.Microseconds(), lim, 1)
	if !decOK.Allowed {
		t.Fatalf("expected allow at exact RetryAfter (%s)", dec.RetryAfter)
	}
}

func TestGCRACost(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 5}
	tUs := lim.EmissionInterval()
	now := int64(0)

	s, dec, _ := GCRA(nil, now, lim, 3)
	if !dec.Allowed {
		t.Fatal("cost 3 on fresh burst-5 bucket should be allowed")
	}
	if dec.Remaining != 2 {
		t.Fatalf("Remaining = %d, want 2", dec.Remaining)
	}
	if s.TAT != now+3*tUs {
		t.Fatalf("TAT = %d, want %d", s.TAT, now+3*tUs)
	}
}

func TestGCRAResetAfter(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 5}
	now := int64(1_000)

	_, dec, ttlUs := GCRA(nil, now, lim, 5)
	wantReset := time.Duration(lim.EffectiveBurst()*lim.EmissionInterval()) * time.Microsecond
	if dec.ResetAfter != wantReset {
		t.Fatalf("ResetAfter = %s, want %s", dec.ResetAfter, wantReset)
	}
	if ttlUs < dec.ResetAfter.Microseconds() {
		t.Fatalf("ttlUs = %d, want >= %d", ttlUs, dec.ResetAfter.Microseconds())
	}
}

func TestGCRAMaxValidResetAfterDoesNotOverflow(t *testing.T) {
	lim := ratelimit.Limit{
		Algorithm: ratelimit.GCRA,
		Rate:      1,
		Period:    ratelimit.MaxPeriod,
		Burst:     142,
	}
	if err := lim.Validate(); err != nil {
		t.Fatalf("Validate() unexpected error: %v", err)
	}

	_, dec, _ := GCRA(nil, 1_000_000, lim, 142)
	if !dec.Allowed {
		t.Fatal("expected full burst drain to be allowed")
	}
	if dec.ResetAfter <= 0 {
		t.Fatalf("ResetAfter = %s, want > 0 (must not overflow)", dec.ResetAfter)
	}
}

func TestGCRAClockGoesBackwards(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 5}
	now := int64(1_000_000)

	s, _, _ := GCRA(nil, now, lim, 5) // TAT = 1_500_000, burstOffset = 500_000
	// Go backwards to 800_000 (< TAT - burstOffset = 1_000_000).
	next, dec, _ := GCRA(&s, 800_000, lim, 1)
	if dec.Allowed {
		t.Fatal("expected denial when clock goes backwards past burstOffset")
	}
	if dec.Remaining != 0 {
		t.Fatalf("Remaining = %d, want 0 (never negative)", dec.Remaining)
	}
	if next.TAT != s.TAT {
		t.Fatalf("denied TAT = %d, want %d", next.TAT, s.TAT)
	}
}

func TestGCRAEquivalentToTokenBucket(t *testing.T) {
	// Period divisible by Rate: T = 100_000 us exact.
	tbLim := ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 5}
	gcraLim := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 5}

	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // deterministic seeded PRNG required by property test
	var tbState *TokenBucketState
	var gcraState *GCRAState
	now := int64(1_000_000)

	for step := range 1000 {
		advance := rng.Int64N(300_000) // 0..300ms
		cost := rng.Int64N(5) + 1      // 1..5
		now += advance

		tbNext, tbDec, _ := TokenBucket(tbState, now, tbLim, cost)
		gcraNext, gcraDec, _ := GCRA(gcraState, now, gcraLim, cost)
		tbState = &tbNext
		gcraState = &gcraNext

		if tbDec.Allowed != gcraDec.Allowed || tbDec.Remaining != gcraDec.Remaining {
			t.Fatalf("step %d (advance=%d, cost=%d): TB=(%v,%d,tokens=%.17g) != GCRA=(%v,%d,tat=%d)",
				step, advance, cost, tbDec.Allowed, tbDec.Remaining, tbNext.Tokens, gcraDec.Allowed, gcraDec.Remaining, gcraNext.TAT)
		}
	}
}
