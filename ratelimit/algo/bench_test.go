package algo

import (
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

var (
	sinkTBState TokenBucketState
	sinkGCRA    GCRAState
	sinkSLState SlidingLogState
	sinkDec     ratelimit.Decision
	sinkTTL     int64
)

func BenchmarkAlgo(b *testing.B) {
	b.Run("token_bucket", func(b *testing.B) {
		b.ReportAllocs()
		lim := ratelimit.Limit{
			Algorithm: ratelimit.TokenBucket,
			Rate:      100_000,
			Period:    time.Second,
			Burst:     100_000,
		}
		var state TokenBucketState
		state.Tokens = float64(lim.EffectiveBurst())
		nowUs := int64(1_000_000)
		// Advance 10us per call so tokens replenish at the same rate they are consumed.
		const stepUs = 10

		for b.Loop() {
			nowUs += stepUs
			state, sinkDec, sinkTTL = TokenBucket(&state, nowUs, lim, 1)
		}
		sinkTBState = state
	})

	b.Run("gcra", func(b *testing.B) {
		b.ReportAllocs()
		lim := ratelimit.Limit{
			Algorithm: ratelimit.GCRA,
			Rate:      100_000,
			Period:    time.Second,
			Burst:     100_000,
		}
		var state GCRAState
		nowUs := int64(1_000_000)
		state.TAT = nowUs
		const stepUs = 10

		for b.Loop() {
			nowUs += stepUs
			state, sinkDec, sinkTTL = GCRA(&state, nowUs, lim, 1)
		}
		sinkGCRA = state
	})

	b.Run("sliding_window_log", func(b *testing.B) {
		b.ReportAllocs()
		// Sliding-window log state size grows with the limit, so fix the limit at 100.
		lim := ratelimit.Limit{
			Algorithm: ratelimit.SlidingWindow,
			Rate:      100,
			Period:    time.Second,
		}
		var state SlidingLogState
		nowUs := int64(1_000_000)
		// Advance 10ms per call (100 req/s) so old entries expire in steady state.
		const stepUs = 10_000

		for b.Loop() {
			nowUs += stepUs
			state, sinkDec, sinkTTL = SlidingLog(&state, nowUs, lim, 1)
		}
		sinkSLState = state
	})
}
