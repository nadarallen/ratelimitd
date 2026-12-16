package algo

import (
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

func decodeFuzzSteps(steps []byte, periodUs, capacity, maxAdvanceUs int64) []struct {
	advanceUs int64
	cost      int64
} {
	const stepBytes = 3
	n := len(steps) / stepBytes
	out := make([]struct {
		advanceUs int64
		cost      int64
	}, 0, n)
	for i := 0; i+stepBytes <= len(steps); i += stepBytes {
		rawAdv := int64(steps[i])<<8 | int64(steps[i+1])
		// Scale 16-bit value across [0, maxAdvanceUs] so we hit both 0-advance bursts and multi-period jumps.
		adv := (rawAdv * maxAdvanceUs) / 65535
		if steps[i] == 0 && steps[i+1] < 16 {
			adv = int64(steps[i+1])
		}
		if adv == 0 && steps[i] == 1 {
			adv = periodUs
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
	f.Add(uint32(10), uint32(5), uint32(1000), []byte{0, 0, 1, 0, 0, 2, 10, 0, 5, 255, 255, 3})
	f.Add(uint32(1), uint32(1), uint32(1), []byte{0, 0, 0, 0, 1, 0, 255, 255, 0})

	f.Fuzz(func(t *testing.T, rawRate, rawBurst, rawPeriodMs uint32, rawSteps []byte) {
		periodMs := clampRange(rawPeriodMs, 1, 60_000)
		maxRate := min(int64(10_000), periodMs*1000)
		rate := clampRange(rawRate, 1, uint32(maxRate)) //nolint:gosec // maxRate is in [1000, 10000]
		burst := clampRange(rawBurst, 0, 10_000)        // 0 means Burst defaults to Rate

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
		periodUs := lim.Period.Microseconds()
		steps := decodeFuzzSteps(rawSteps, periodUs, capacity, periodUs*2)

		var st *TokenBucketState
		now := int64(1_000_000)
		allowed := make([]fuzzEvent, 0, len(steps))

		for i, step := range steps {
			now += step.advanceUs
			next, dec, _ := TokenBucket(st, now, lim, step.cost)
			st = &next
			if !dec.Allowed {
				// Retrying after exactly RetryAfter must succeed.
				if _, retry, _ := TokenBucket(&next, now+dec.RetryAfter.Microseconds(), lim, step.cost); !retry.Allowed {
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

		if got := maxWindowCost(allowed, periodUs, true); got > capacity+rate {
			t.Fatalf("max cost in Period (%d) > capacity+rate (%d+%d)", got, capacity, rate)
		}
	})
}

func FuzzGCRAInvariants(f *testing.F) {
	f.Add(uint32(10), uint32(5), uint32(1000), []byte{0, 0, 1, 0, 0, 2, 10, 0, 5, 255, 255, 3})
	f.Add(uint32(1500), uint32(10), uint32(2), []byte{0, 1, 0, 0, 1, 0, 0, 1, 0})

	f.Fuzz(func(t *testing.T, rawRate, rawBurst, rawPeriodMs uint32, rawSteps []byte) {
		periodMs := clampRange(rawPeriodMs, 1, 60_000)
		maxRate := min(int64(10_000), periodMs*1000)
		rate := clampRange(rawRate, 1, uint32(maxRate)) //nolint:gosec // maxRate is in [1000, 10000]
		burst := clampRange(rawBurst, 0, 10_000)        // 0 means Burst defaults to Rate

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
		periodUs := lim.Period.Microseconds()
		steps := decodeFuzzSteps(rawSteps, periodUs, capacity, periodUs*2)

		var st *GCRAState
		now := int64(1_000_000)
		allowed := make([]fuzzEvent, 0, len(steps))

		for i, step := range steps {
			now += step.advanceUs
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
				allowed = append(allowed, fuzzEvent{atUs: now, cost: step.cost})
			}
		}

		if got := maxWindowCost(allowed, periodUs, true); got > capacity+rate {
			t.Fatalf("max cost in Period (%d) > capacity+rate (%d+%d)", got, capacity, rate)
		}
	})
}

func FuzzSlidingLogInvariants(f *testing.F) {
	f.Add(uint32(5), uint32(1000), []byte{0, 0, 1, 0, 1, 2, 10, 0, 3, 255, 255, 1})
	f.Add(uint32(1), uint32(1), []byte{0, 0, 0, 0, 1, 0, 255, 255, 0})

	f.Fuzz(func(t *testing.T, rawRate, rawPeriodMs uint32, rawSteps []byte) {
		rate := clampRange(rawRate, 1, ratelimit.MaxSlidingWindowRate)
		periodMs := clampRange(rawPeriodMs, 1, 60_000)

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
		now := int64(1_000_000)
		allowed := make([]fuzzEvent, 0, len(steps))

		for i, step := range steps {
			now += step.advanceUs
			next, dec, _ := SlidingLog(st, now, lim, step.cost)
			st = &next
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

		// Sliding-window log enforces the limit over any half-open window (t-Period, t].
		if got := maxWindowCost(allowed, periodUs, false); got > rate {
			t.Fatalf("max cost in sliding window (%d) > rate (%d)", got, rate)
		}
	})
}
