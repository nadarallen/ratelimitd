package algo

import (
	"sort"
	"time"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

// SlidingLogState holds the persistent state for the sliding-window log algorithm.
type SlidingLogState struct {
	Entries []int64 // sorted ascending, microseconds
}

// SlidingLog applies one request of size cost at nowUs using an exact
// sliding-window log over (nowUs-Period, nowUs]. Passing state == nil
// starts with an empty log. It returns the updated state, the rate-limit
// decision, and the state TTL in microseconds.
// The limit and cost are assumed to be pre-validated.
//
// The input slice is never modified within its length. The returned
// Entries may share its backing array (reslice or append), so the caller
// transfers ownership of state to the returned value and must not reuse
// the old state afterwards.
func SlidingLog(state *SlidingLogState, nowUs int64, l ratelimit.Limit, cost int64) (SlidingLogState, ratelimit.Decision, int64) {
	periodUs := l.Period.Microseconds()
	cutoff := nowUs - periodUs

	// Prune by reslicing: reading never writes, so the caller's slice is
	// not corrupted. The result may alias state.Entries.
	var pruned []int64
	if state != nil && len(state.Entries) > 0 {
		idx := sort.Search(len(state.Entries), func(i int) bool {
			return state.Entries[i] > cutoff
		})
		pruned = state.Entries[idx:]
	}

	count := int64(len(pruned))
	var allowed bool
	var remaining int64
	var retryAfterUs int64
	entries := pruned

	if count+cost <= l.Rate {
		allowed = true
		remaining = l.Rate - count - cost
		if len(pruned) == 0 || nowUs >= pruned[len(pruned)-1] {
			// Common case: append in place (amortised O(cost)).
			for range cost {
				entries = append(entries, nowUs)
			}
		} else {
			// Keep Entries sorted ascending even if clock skews backwards.
			out := make([]int64, len(pruned)+int(cost))
			pos := sort.Search(len(pruned), func(i int) bool {
				return pruned[i] > nowUs
			})
			copy(out[:pos], pruned[:pos])
			for i := pos; i < pos+int(cost); i++ {
				out[i] = nowUs
			}
			copy(out[pos+int(cost):], pruned[pos:])
			entries = out
		}
	} else {
		allowed = false
		remaining = l.Rate - count
		k := count + cost - l.Rate
		retryAfterUs = entries[k-1] + periodUs - nowUs
	}

	var resetAfterUs int64
	if len(entries) > 0 {
		resetAfterUs = entries[len(entries)-1] + periodUs - nowUs
	}
	// Entries in the future (clock skew) can outlive the period.
	ttlUs := max(periodUs, resetAfterUs) + ttlGraceUs

	newState := SlidingLogState{Entries: entries}
	dec := ratelimit.Decision{
		Allowed:    allowed,
		Limit:      l.Rate,
		Remaining:  remaining,
		RetryAfter: time.Duration(retryAfterUs) * time.Microsecond,
		ResetAfter: time.Duration(resetAfterUs) * time.Microsecond,
	}
	return newState, dec, ttlUs
}
