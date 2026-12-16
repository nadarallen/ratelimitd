package algo

import (
	"slices"
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

func TestSlidingLogAllowsRateInWindow(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 3, Period: time.Second}
	var st *SlidingLogState
	now := int64(0)

	for i := range 3 {
		s, dec, _ := SlidingLog(st, now, lim, 1)
		st = &s
		if !dec.Allowed {
			t.Fatalf("request %d denied", i+1)
		}
		if dec.Remaining != int64(2-i) {
			t.Fatalf("request %d Remaining = %d, want %d", i+1, dec.Remaining, 2-i)
		}
		if dec.Limit != 3 {
			t.Fatalf("request %d Limit = %d, want 3", i+1, dec.Limit)
		}
	}

	_, dec, ttlUs := SlidingLog(st, now, lim, 1)
	if dec.Allowed {
		t.Fatal("4th request unexpectedly allowed")
	}
	if dec.RetryAfter != time.Second {
		t.Fatalf("RetryAfter = %s, want 1s", dec.RetryAfter)
	}
	if dec.Remaining != 0 {
		t.Fatalf("Remaining = %d, want 0", dec.Remaining)
	}
	if ttlUs < lim.Period.Microseconds() {
		t.Fatalf("ttlUs = %d, want >= %d", ttlUs, lim.Period.Microseconds())
	}
}

func TestSlidingLogBoundaryIsExclusive(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 1, Period: time.Second}

	// Request at t=0.
	s, dec, _ := SlidingLog(nil, 0, lim, 1)
	if !dec.Allowed {
		t.Fatal("request at t=0 denied")
	}

	// At t=Period-1us, t=0 is still in (now-Period, now], so denied.
	_, dec, _ = SlidingLog(&s, lim.Period.Microseconds()-1, lim, 1)
	if dec.Allowed {
		t.Fatal("request at Period-1us should be denied")
	}

	// At exactly t=Period, t=0 equals now-Period and is excluded from (now-Period, now].
	_, dec, _ = SlidingLog(&s, lim.Period.Microseconds(), lim, 1)
	if !dec.Allowed {
		t.Fatal("request at exact t=Period should be allowed")
	}
}

func TestSlidingLogNoBoundaryBurst(t *testing.T) {
	// Unlike fixed-window counters (which reset at t=1.0s and would allow 3 requests
	// at 0.9s plus 3 more at 1.1s, i.e., 6 requests in 200ms), sliding-window log
	// enforces the limit across any rolling window of length Period.
	lim := ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 3, Period: time.Second}
	t09 := (900 * time.Millisecond).Microseconds()
	t11 := (1100 * time.Millisecond).Microseconds()

	s, dec, _ := SlidingLog(nil, t09, lim, 3)
	if !dec.Allowed {
		t.Fatal("3 requests at 0.9s should be allowed")
	}

	_, dec, _ = SlidingLog(&s, t11, lim, 1)
	if dec.Allowed {
		t.Fatal("request at 1.1s should be denied due to 3 hits at 0.9s")
	}
}

func TestSlidingLogRetryAfterWithCost(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 3, Period: time.Second}
	st := &SlidingLogState{
		Entries: []int64{
			0,
			(100 * time.Millisecond).Microseconds(),
			(200 * time.Millisecond).Microseconds(),
		},
	}

	// At 500ms, requesting cost 2 when 3 entries exist: need 2 entries to expire
	// (0ms and 100ms), so RetryAfter = 100ms + 1s - 500ms = 600ms.
	now := (500 * time.Millisecond).Microseconds()
	_, dec, _ := SlidingLog(st, now, lim, 2)
	if dec.Allowed {
		t.Fatal("expected denial for cost 2 when log has 3/3")
	}
	if dec.RetryAfter != 600*time.Millisecond {
		t.Fatalf("RetryAfter = %s, want 600ms", dec.RetryAfter)
	}
}

func TestSlidingLogResetAfter(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 3, Period: time.Second}

	// Empty log, cost 1 (allowed): the only entry is the new one.
	_, decEmpty, _ := SlidingLog(nil, 500_000, lim, 1)
	if decEmpty.ResetAfter != time.Second {
		t.Fatalf("empty log ResetAfter = %s, want 1s", decEmpty.ResetAfter)
	}

	// Non-empty log: entries at 100ms, 200ms, 300ms; checked at 500ms with cost 1 (denied).
	// Newest entry is 300ms, so ResetAfter = 300ms + 1s - 500ms = 800ms.
	st := &SlidingLogState{
		Entries: []int64{100_000, 200_000, 300_000},
	}
	_, dec, _ := SlidingLog(st, 500_000, lim, 1)
	if dec.Allowed {
		t.Fatal("expected denial")
	}
	if dec.ResetAfter != 800*time.Millisecond {
		t.Fatalf("ResetAfter = %s, want 800ms", dec.ResetAfter)
	}
}

func TestSlidingLogDenyDoesNotMutate(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 3, Period: time.Second}
	orig := []int64{
		0,                                       // expires at 1500ms
		(600 * time.Millisecond).Microseconds(), // kept
		(700 * time.Millisecond).Microseconds(), // kept
		(800 * time.Millisecond).Microseconds(), // kept
	}
	origCopy := slices.Clone(orig)
	st := &SlidingLogState{Entries: orig}

	now := (1500 * time.Millisecond).Microseconds()
	next, dec, _ := SlidingLog(st, now, lim, 1)
	if dec.Allowed {
		t.Fatal("expected denial with 3 active entries")
	}
	if !slices.Equal(st.Entries, origCopy) {
		t.Fatalf("input state was mutated: got %v, want %v", st.Entries, origCopy)
	}
	wantPruned := []int64{
		(600 * time.Millisecond).Microseconds(),
		(700 * time.Millisecond).Microseconds(),
		(800 * time.Millisecond).Microseconds(),
	}
	if !slices.Equal(next.Entries, wantPruned) {
		t.Fatalf("returned entries = %v, want %v", next.Entries, wantPruned)
	}

	// An allowed call appends past the pruned view; the input's own
	// elements must stay intact.
	lim.Rate = 10
	if _, dec, _ = SlidingLog(st, now, lim, 1); !dec.Allowed {
		t.Fatal("expected allow with higher rate")
	}
	if !slices.Equal(st.Entries, origCopy) {
		t.Fatalf("input state was mutated on allow: got %v, want %v", st.Entries, origCopy)
	}
}

// BenchmarkSlidingLogFull measures a near-full log (rate 10000) on the allow
// and deny paths.
func BenchmarkSlidingLogFull(b *testing.B) {
	lim := ratelimit.Limit{
		Algorithm: ratelimit.SlidingWindow,
		Rate:      10_000,
		Period:    time.Second,
	}
	newEntries := func(n int) []int64 {
		entries := make([]int64, n)
		for i := range entries {
			entries[i] = int64(i) * 100
		}
		return entries
	}

	b.Run("allowed", func(b *testing.B) {
		const initial = 9_000
		st := SlidingLogState{Entries: newEntries(initial)}
		now := int64(initial) * 100
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			now += 100
			next, dec, _ := SlidingLog(&st, now, lim, 1)
			if !dec.Allowed {
				b.Fatal("expected allow in steady state")
			}
			st = next
		}
	})

	b.Run("denied", func(b *testing.B) {
		st := SlidingLogState{Entries: newEntries(10_000)}
		now := int64(9_999) * 100
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			_, dec, _ := SlidingLog(&st, now, lim, 1)
			if dec.Allowed {
				b.Fatal("expected deny on a full log")
			}
		}
	})
}

func TestSlidingLogTTLCoversFutureEntries(t *testing.T) {
	lim := ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 3, Period: time.Second}
	// A newest entry 2s in the future (clock skew) outlives one period.
	st := &SlidingLogState{Entries: []int64{3_000_000}}
	_, dec, ttlUs := SlidingLog(st, 1_000_000, lim, 1)
	if ttlUs < dec.ResetAfter.Microseconds() {
		t.Fatalf("ttl %dus shorter than ResetAfter %s", ttlUs, dec.ResetAfter)
	}
}
