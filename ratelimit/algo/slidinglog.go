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
func SlidingLog(state *SlidingLogState, nowUs int64, l ratelimit.Limit, cost int64) (SlidingLogState, ratelimit.Decision, int64) {
	periodUs := l.Period.Microseconds()
	cutoff := nowUs - periodUs

	var pruned []int64
	if state != nil && len(state.Entries) > 0 {
		idx := sort.Search(len(state.Entries), func(i int) bool {
			return state.Entries[i] > cutoff
		})
		if idx < len(state.Entries) {
			pruned = make([]int64, len(state.Entries)-idx)
			copy(pruned, state.Entries[idx:])
		}
	}

	count := int64(len(pruned))
	var allowed bool
	var remaining int64
	var retryAfterUs int64
	entries := pruned

	if count+cost <= l.Rate {
		allowed = true
		remaining = l.Rate - count - cost
		if cost > 0 {
			out := make([]int64, len(pruned)+int(cost))
			if len(pruned) == 0 || nowUs >= pruned[len(pruned)-1] {
				copy(out, pruned)
				for i := len(pruned); i < len(out); i++ {
					out[i] = nowUs
				}
			} else {
				// Keep Entries sorted ascending even if clock skews backwards.
				pos := sort.Search(len(pruned), func(i int) bool {
					return pruned[i] > nowUs
				})
				copy(out[:pos], pruned[:pos])
				for i := pos; i < pos+int(cost); i++ {
					out[i] = nowUs
				}
				copy(out[pos+int(cost):], pruned[pos:])
			}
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
	ttlUs := periodUs + ttlGraceUs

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
