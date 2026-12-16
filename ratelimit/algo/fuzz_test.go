package algo

import (
	"slices"
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

type fuzzEvent struct {
	atUs int64
	cost int64
}

func clampRange(v, lo, hi uint32) int64 {
	span := hi - lo + 1
	return int64(lo + v%span)
}

func decodeFuzzPeriodMs(raw uint64) int64 {
	const maxPeriodMs = uint64(ratelimit.MaxPeriod / time.Millisecond)
	if raw == 0 {
		return 1
	}
	// Preserve small explicit seeds (1, 2, 1000) and keep short periods well
	// represented alongside multi-month periods up to MaxPeriod (> 60s).
	if raw <= 60_000 {
		return int64(raw) //nolint:gosec // <= 60_000
	}
	if raw%4 == 0 {
		return int64(1 + (raw/4)%60_000) //nolint:gosec // <= 60_000
	}
	return int64(1 + raw%maxPeriodMs) //nolint:gosec // <= maxPeriodMs < MaxInt64
}

func decodeFuzzSteps(steps []byte, periodUs, capacity, maxAdvanceUs int64) []struct {
	advanceUs int64
	cost      int64
} {
	const stepBytes = 3
	const negBase = 224 // 224..255 (~12.5% of steps) encode negative clock skew
	const maxPosRaw = negBase*256 - 1
	const maxNegRaw = (256-negBase)*256 - 1

	n := len(steps) / stepBytes
	out := make([]struct {
		advanceUs int64
		cost      int64
	}, 0, n)
	for i := 0; i+stepBytes <= len(steps); i += stepBytes {
		var adv int64
		if steps[i] >= negBase {
			rawNeg := int64(steps[i]-negBase)<<8 | int64(steps[i+1])
			adv = -(1 + (rawNeg*maxAdvanceUs)/maxNegRaw)
		} else {
			rawAdv := int64(steps[i])<<8 | int64(steps[i+1])
			// Scale across [0, maxAdvanceUs] to hit both 0-advance bursts and multi-period jumps.
			adv = (rawAdv * maxAdvanceUs) / maxPosRaw
			if steps[i] == 0 && steps[i+1] < 16 {
				adv = int64(steps[i+1])
			}
			if adv == 0 && steps[i] == 1 {
				adv = periodUs
			}
		}
		cost := 1 + int64(steps[i+2])%capacity
		out = append(out, struct {
			advanceUs int64
			cost      int64
		}{advanceUs: adv, cost: cost})
	}
	return out
}

func maxWindowCost(events []fuzzEvent, windowUs int64, inclusiveEnd bool) int64 {
	var best, sum int64
	left := 0
	for right, ev := range events {
		sum += ev.cost
		for left <= right {
			diff := ev.atUs - events[left].atUs
			inWindow := diff < windowUs
			if inclusiveEnd {
				inWindow = diff <= windowUs
			}
			if inWindow {
				break
			}
			sum -= events[left].cost
			left++
		}
		if sum > best {
			best = sum
		}
	}
	return best
}

func FuzzTokenBucketInvariants(f *testing.F) {
	f.Add(uint32(10), uint32(5), uint64(1000), []byte{0, 0, 1, 0, 0, 2, 10, 0, 5, 223, 255, 3})
	f.Add(uint32(1), uint32(1), uint64(1), []byte{0, 0, 0, 0, 1, 0, 223, 255, 0})
	// High rate (> Period_us), period > 60s, and negative clock skew.
	f.Add(uint32(5000), uint32(0), uint64(1), []byte{0, 0, 4, 240, 0, 1, 0, 1, 1})
	f.Add(uint32(100), uint32(10), uint64(3_600_000), []byte{0, 0, 9, 230, 0, 1, 20, 0, 2})

	f.Fuzz(func(t *testing.T, rawRate, rawBurst uint32, rawPeriodMs uint64, rawSteps []byte) {
		periodMs := decodeFuzzPeriodMs(rawPeriodMs)
		rate := clampRange(rawRate, 1, 10_000)
		periodUs := periodMs * 1000
		tUs := max(int64(1), (periodUs+rate-1)/rate)
		maxBurst := min(int64(10_000), ratelimit.MaxResetMicros/tUs)
		burst := clampRange(rawBurst, 0, uint32(maxBurst)) //nolint:gosec // maxBurst <= 10_000

		lim := ratelimit.Limit{
			Algorithm: ratelimit.TokenBucket,
			Rate:      rate,
			Period:    time.Duration(periodMs) * time.Millisecond,
			Burst:     burst,
		}
		if err := lim.Validate(); err != nil {
			t.Fatalf("clamped limit invalid: %v", err)
		}

		capacity := lim.Capacity()
		steps := decodeFuzzSteps(rawSteps, periodUs, capacity, periodUs*2)

		var st *TokenBucketState
		now := int64(1_700_000_000_000_000)
		var monotonicNow int64
		allowed := make([]fuzzEvent, 0, len(steps))

		for i, step := range steps {
			if now+step.advanceUs >= 0 {
				now += step.advanceUs
			}
			if i == 0 {
				monotonicNow = now
			} else {
				monotonicNow = max(monotonicNow, now)
			}
			next, dec, _ := TokenBucket(st, now, lim, step.cost)
			st = &next
			if !dec.Allowed {
				// Per §4.1, TB measures RetryAfter from max(last, now).
				retryAt := max(now, next.Last) + dec.RetryAfter.Microseconds()
				if _, retry, _ := TokenBucket(&next, retryAt, lim, step.cost); !retry.Allowed {
					t.Fatalf("step %d: denied again after RetryAfter=%s", i, dec.RetryAfter)
				}
			}

			if dec.Remaining < 0 || dec.Remaining > capacity {
				t.Fatalf("step %d: Remaining=%d out of [0, %d]", i, dec.Remaining, capacity)
			}
			if (dec.RetryAfter == 0) != dec.Allowed {
				t.Fatalf("step %d: Allowed=%v with RetryAfter=%s", i, dec.Allowed, dec.RetryAfter)
			}
			if dec.Allowed {
				allowed = append(allowed, fuzzEvent{atUs: monotonicNow, cost: step.cost})
			}
		}

		if got := maxWindowCost(allowed, periodUs, true); got > capacity+rate {
			t.Fatalf("max cost in Period (%d) > capacity+rate (%d+%d)", got, capacity, rate)
		}
	})
}

func FuzzGCRAInvariants(f *testing.F) {
	f.Add(uint32(10), uint32(5), uint64(1000), []byte{0, 0, 1, 0, 0, 2, 10, 0, 5, 223, 255, 3})
	f.Add(uint32(1500), uint32(10), uint64(2), []byte{0, 1, 0, 0, 1, 0, 0, 1, 0})
	// Period > 60s and negative clock skew.
	f.Add(uint32(100), uint32(10), uint64(3_600_000), []byte{0, 0, 9, 230, 0, 1, 20, 0, 2})

	f.Fuzz(func(t *testing.T, rawRate, rawBurst uint32, rawPeriodMs uint64, rawSteps []byte) {
		periodMs := decodeFuzzPeriodMs(rawPeriodMs)
		periodUs := periodMs * 1000
		maxRate := min(int64(10_000), periodUs)
		rate := clampRange(rawRate, 1, uint32(maxRate)) //nolint:gosec // maxRate is in [1000, 10000]
		tUs := max(int64(1), (periodUs+rate-1)/rate)
		maxBurst := min(int64(10_000), ratelimit.MaxResetMicros/tUs)
		burst := clampRange(rawBurst, 0, uint32(maxBurst)) //nolint:gosec // maxBurst <= 10_000

		lim := ratelimit.Limit{
			Algorithm: ratelimit.GCRA,
			Rate:      rate,
			Period:    time.Duration(periodMs) * time.Millisecond,
			Burst:     burst,
		}
		if err := lim.Validate(); err != nil {
			t.Fatalf("clamped limit invalid: %v", err)
		}

		capacity := lim.Capacity()
		steps := decodeFuzzSteps(rawSteps, periodUs, capacity, periodUs*2)

		var st *GCRAState
		now := int64(1_700_000_000_000_000)
		var monotonicNow int64
		allowed := make([]fuzzEvent, 0, len(steps))

		for i, step := range steps {
			if now+step.advanceUs >= 0 {
				now += step.advanceUs
			}
			if i == 0 {
				monotonicNow = now
			} else {
				monotonicNow = max(monotonicNow, now)
			}
			next, dec, _ := GCRA(st, now, lim, step.cost)
			st = &next
			if !dec.Allowed {
				// Retrying after exactly RetryAfter must succeed.
				if _, retry, _ := GCRA(&next, now+dec.RetryAfter.Microseconds(), lim, step.cost); !retry.Allowed {
					t.Fatalf("step %d: denied again after RetryAfter=%s", i, dec.RetryAfter)
				}
			}

			if dec.Remaining < 0 || dec.Remaining > capacity {
				t.Fatalf("step %d: Remaining=%d out of [0, %d]", i, dec.Remaining, capacity)
			}
			if (dec.RetryAfter == 0) != dec.Allowed {
				t.Fatalf("step %d: Allowed=%v with RetryAfter=%s", i, dec.Allowed, dec.RetryAfter)
			}
			if dec.Allowed {
				allowed = append(allowed, fuzzEvent{atUs: monotonicNow, cost: step.cost})
			}
		}

		if got := maxWindowCost(allowed, periodUs, true); got > capacity+rate {
			t.Fatalf("max cost in Period (%d) > capacity+rate (%d+%d)", got, capacity, rate)
		}
	})
}

func FuzzSlidingLogInvariants(f *testing.F) {
	f.Add(uint32(5), uint64(1000), []byte{0, 0, 1, 0, 1, 2, 10, 0, 3, 223, 255, 1})
	f.Add(uint32(1), uint64(1), []byte{0, 0, 0, 0, 1, 0, 223, 255, 0})
	// Period > 60s and negative clock skew.
	f.Add(uint32(5), uint64(3_600_000), []byte{0, 0, 2, 230, 0, 1, 10, 0, 1})

	f.Fuzz(func(t *testing.T, rawRate uint32, rawPeriodMs uint64, rawSteps []byte) {
		rate := clampRange(rawRate, 1, ratelimit.MaxSlidingWindowRate)
		periodMs := decodeFuzzPeriodMs(rawPeriodMs)

		lim := ratelimit.Limit{
			Algorithm: ratelimit.SlidingWindow,
			Rate:      rate,
			Period:    time.Duration(periodMs) * time.Millisecond,
		}
		if err := lim.Validate(); err != nil {
			t.Fatalf("clamped limit invalid: %v", err)
		}

		capacity := lim.Capacity()
		periodUs := lim.Period.Microseconds()
		steps := decodeFuzzSteps(rawSteps, periodUs, capacity, periodUs*2)

		var st *SlidingLogState
		now := int64(1_700_000_000_000_000)
		hadSkew := false
		allowed := make([]fuzzEvent, 0, len(steps))

		for i, step := range steps {
			if step.advanceUs < 0 {
				hadSkew = true
			}
			if now+step.advanceUs >= 0 {
				now += step.advanceUs
			}
			next, dec, _ := SlidingLog(st, now, lim, step.cost)
			st = &next

			if !slices.IsSorted(next.Entries) {
				t.Fatalf("step %d: Entries not sorted ascending", i)
			}
			if int64(len(next.Entries)) > rate {
				t.Fatalf("step %d: len(Entries)=%d > rate=%d", i, len(next.Entries), rate)
			}
			if dec.Remaining != rate-int64(len(next.Entries)) {
				t.Fatalf("step %d: Remaining=%d, want %d", i, dec.Remaining, rate-int64(len(next.Entries)))
			}
			if !dec.Allowed {
				// Retrying after exactly RetryAfter must succeed.
				if _, retry, _ := SlidingLog(&next, now+dec.RetryAfter.Microseconds(), lim, step.cost); !retry.Allowed {
					t.Fatalf("step %d: denied again after RetryAfter=%s", i, dec.RetryAfter)
				}
			}

			if dec.Remaining < 0 || dec.Remaining > capacity {
				t.Fatalf("step %d: Remaining=%d out of [0, %d]", i, dec.Remaining, capacity)
			}
			if (dec.RetryAfter == 0) != dec.Allowed {
				t.Fatalf("step %d: Allowed=%v with RetryAfter=%s", i, dec.Allowed, dec.RetryAfter)
			}
			if dec.Allowed {
				allowed = append(allowed, fuzzEvent{atUs: now, cost: step.cost})
			}
		}

		// Sliding-window log enforces the limit over any half-open window (t-Period, t]
		// on monotonic timelines.
		if !hadSkew {
			if got := maxWindowCost(allowed, periodUs, false); got > rate {
				t.Fatalf("max cost in sliding window (%d) > rate (%d)", got, rate)
			}
		}
	})
}
