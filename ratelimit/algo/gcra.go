package algo

import (
	"time"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

// GCRAState holds the persistent state for the Generic Cell Rate Algorithm.
type GCRAState struct {
	TAT int64 // Theoretical Arrival Time in microseconds
}

// GCRA applies one request of size cost at nowUs using the Generic Cell Rate
// Algorithm. Passing state == nil initializes TAT to nowUs. It returns the
// updated state, the rate-limit decision, and the state TTL in microseconds.
// On denial, the returned state equals the input (or {TAT: nowUs} if nil).
// The limit and cost are assumed to be pre-validated.
func GCRA(state *GCRAState, nowUs int64, l ratelimit.Limit, cost int64) (GCRAState, ratelimit.Decision, int64) {
	burst := l.EffectiveBurst()
	t := l.EmissionInterval()

	tat := nowUs
	if state != nil && state.TAT > tat {
		tat = state.TAT
	}

	increment := t * cost
	burstOffset := t * burst
	newTat := tat + increment
	allowAt := newTat - burstOffset
	diff := nowUs - allowAt

	var allowed bool
	var outTAT int64
	var remaining int64
	var retryAfterUs int64
	var resetAfterUs int64

	if diff >= 0 {
		allowed = true
		outTAT = newTat
		remaining = diff / t
		resetAfterUs = newTat - nowUs
	} else {
		allowed = false
		outTAT = tat
		avail := nowUs - (tat - burstOffset)
		if avail < 0 {
			avail = 0
		}
		remaining = avail / t
		retryAfterUs = -diff
		resetAfterUs = tat - nowUs
	}

	ttlUs := resetAfterUs + ttlGraceUs
	newState := GCRAState{TAT: outTAT}
	dec := ratelimit.Decision{
		Allowed:    allowed,
		Limit:      burst,
		Remaining:  remaining,
		RetryAfter: time.Duration(retryAfterUs) * time.Microsecond,
		ResetAfter: time.Duration(resetAfterUs) * time.Microsecond,
	}
	return newState, dec, ttlUs
}
