package algo

import (
	"math"
	"time"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

const ttlGraceUs = 1000 // 1 ms in microseconds

// TokenBucketState holds the persistent state for the token-bucket algorithm.
type TokenBucketState struct {
	Tokens float64
	Last   int64 // microseconds
}

// TokenBucket applies one request of size cost at nowUs using the token-bucket
// algorithm. Passing state == nil initializes a full bucket. It returns the
// updated state, the rate-limit decision, and the state TTL in microseconds.
// The limit and cost are assumed to be pre-validated.
func TokenBucket(state *TokenBucketState, nowUs int64, l ratelimit.Limit, cost int64) (TokenBucketState, ratelimit.Decision, int64) {
	burst := l.EffectiveBurst()
	b := float64(burst)
	r := float64(l.Rate) / float64(l.Period.Microseconds())

	var tokens float64
	var last int64
	if state == nil {
		tokens = b
		last = nowUs
	} else {
		tokens = state.Tokens
		last = state.Last
	}

	elapsed := max(int64(0), nowUs-last)
	// Explicit float64() prevents FMA fusion (e.g. arm64 FMADDD, amd64-v3 VFMADD)
	// so rounding matches Redis Lua bit-for-bit.
	tokens = min(b, tokens+float64(float64(elapsed)*r))
	last = max(last, nowUs)

	var allowed bool
	var retryAfterUs int64
	costF := float64(cost)
	if tokens >= costF {
		tokens -= costF
		allowed = true
	} else {
		retryAfterUs = ceilWaitUs(tokens, costF, r)
	}

	remaining := int64(math.Floor(tokens))
	resetAfterUs := ceilWaitUs(tokens, b, r)
	ttlUs := resetAfterUs + ttlGraceUs

	newState := TokenBucketState{
		Tokens: tokens,
		Last:   last,
	}
	dec := ratelimit.Decision{
		Allowed:    allowed,
		Limit:      burst,
		Remaining:  remaining,
		RetryAfter: time.Duration(retryAfterUs) * time.Microsecond,
		ResetAfter: time.Duration(resetAfterUs) * time.Microsecond,
	}
	return newState, dec, ttlUs
}

func ceilWaitUs(tokens, target, r float64) int64 {
	if tokens >= target {
		return 0
	}
	us := int64(math.Ceil((target - tokens) / r))
	// Guard against float rounding leaving tokens + us*r 1µs short of target.
	for tokens+float64(float64(us)*r) < target {
		us++
	}
	return us
}
