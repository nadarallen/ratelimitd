package ratelimittest

import (
	"strings"
	"time"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

type step struct {
	advance time.Duration
	key     string
	limit   ratelimit.Limit
	cost    int64
	want    ratelimit.Decision
	wantErr error
}

type scenario struct {
	name  string
	steps []step
}

func allScenarios() []scenario {
	tbBurst := ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 3}
	tbRefill := ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 2}
	gcraBurst := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 3}
	gcraSteady := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 2}
	swlExpiry := ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 2, Period: time.Second}
	swlCost := ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 4, Period: time.Second}
	isolatedLim := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 10, Period: time.Second, Burst: 1}

	return []scenario{
		{
			name: "token_bucket/burst_then_deny",
			steps: []step{
				{
					key: "k1", limit: tbBurst, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 3, Remaining: 2, RetryAfter: 0, ResetAfter: 100 * time.Millisecond},
				},
				{
					key: "k1", limit: tbBurst, cost: 2,
					want: ratelimit.Decision{Allowed: true, Limit: 3, Remaining: 0, RetryAfter: 0, ResetAfter: 300 * time.Millisecond},
				},
				{
					key: "k1", limit: tbBurst, cost: 1,
					want: ratelimit.Decision{Allowed: false, Limit: 3, Remaining: 0, RetryAfter: 100 * time.Millisecond, ResetAfter: 300 * time.Millisecond},
				},
			},
		},
		{
			name: "token_bucket/refill",
			steps: []step{
				{
					key: "k1", limit: tbRefill, cost: 2,
					want: ratelimit.Decision{Allowed: true, Limit: 2, Remaining: 0, RetryAfter: 0, ResetAfter: 200 * time.Millisecond},
				},
				{
					advance: 50 * time.Millisecond, key: "k1", limit: tbRefill, cost: 1,
					want: ratelimit.Decision{Allowed: false, Limit: 2, Remaining: 0, RetryAfter: 50 * time.Millisecond, ResetAfter: 150 * time.Millisecond},
				},
				{
					advance: 50 * time.Millisecond, key: "k1", limit: tbRefill, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 2, Remaining: 0, RetryAfter: 0, ResetAfter: 200 * time.Millisecond},
				},
				{
					advance: 500 * time.Millisecond, key: "k1", limit: tbRefill, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 2, Remaining: 1, RetryAfter: 0, ResetAfter: 100 * time.Millisecond},
				},
			},
		},
		{
			name: "gcra/burst_then_deny",
			steps: []step{
				{
					key: "k1", limit: gcraBurst, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 3, Remaining: 2, RetryAfter: 0, ResetAfter: 100 * time.Millisecond},
				},
				{
					key: "k1", limit: gcraBurst, cost: 2,
					want: ratelimit.Decision{Allowed: true, Limit: 3, Remaining: 0, RetryAfter: 0, ResetAfter: 300 * time.Millisecond},
				},
				{
					key: "k1", limit: gcraBurst, cost: 1,
					want: ratelimit.Decision{Allowed: false, Limit: 3, Remaining: 0, RetryAfter: 100 * time.Millisecond, ResetAfter: 300 * time.Millisecond},
				},
			},
		},
		{
			name: "gcra/steady_rate",
			steps: []step{
				{
					key: "k1", limit: gcraSteady, cost: 2,
					want: ratelimit.Decision{Allowed: true, Limit: 2, Remaining: 0, RetryAfter: 0, ResetAfter: 200 * time.Millisecond},
				},
				{
					advance: 100 * time.Millisecond, key: "k1", limit: gcraSteady, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 2, Remaining: 0, RetryAfter: 0, ResetAfter: 200 * time.Millisecond},
				},
				{
					advance: 99 * time.Millisecond, key: "k1", limit: gcraSteady, cost: 1,
					want: ratelimit.Decision{Allowed: false, Limit: 2, Remaining: 0, RetryAfter: time.Millisecond, ResetAfter: 101 * time.Millisecond},
				},
				{
					advance: time.Millisecond, key: "k1", limit: gcraSteady, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 2, Remaining: 0, RetryAfter: 0, ResetAfter: 200 * time.Millisecond},
				},
			},
		},
		{
			name: "sliding_window_log/window_expiry",
			steps: []step{
				{
					key: "k1", limit: swlExpiry, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 2, Remaining: 1, RetryAfter: 0, ResetAfter: time.Second},
				},
				{
					advance: 200 * time.Millisecond, key: "k1", limit: swlExpiry, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 2, Remaining: 0, RetryAfter: 0, ResetAfter: time.Second},
				},
				{
					advance: 799 * time.Millisecond, key: "k1", limit: swlExpiry, cost: 1,
					want: ratelimit.Decision{Allowed: false, Limit: 2, Remaining: 0, RetryAfter: time.Millisecond, ResetAfter: 201 * time.Millisecond},
				},
				{
					advance: time.Millisecond, key: "k1", limit: swlExpiry, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 2, Remaining: 0, RetryAfter: 0, ResetAfter: time.Second},
				},
			},
		},
		{
			name: "sliding_window_log/cost",
			steps: []step{
				{
					key: "k1", limit: swlCost, cost: 2,
					want: ratelimit.Decision{Allowed: true, Limit: 4, Remaining: 2, RetryAfter: 0, ResetAfter: time.Second},
				},
				{
					advance: 300 * time.Millisecond, key: "k1", limit: swlCost, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 4, Remaining: 1, RetryAfter: 0, ResetAfter: time.Second},
				},
				{
					advance: 200 * time.Millisecond, key: "k1", limit: swlCost, cost: 2,
					want: ratelimit.Decision{Allowed: false, Limit: 4, Remaining: 1, RetryAfter: 500 * time.Millisecond, ResetAfter: 800 * time.Millisecond},
				},
				{
					advance: 500 * time.Millisecond, key: "k1", limit: swlCost, cost: 2,
					want: ratelimit.Decision{Allowed: true, Limit: 4, Remaining: 1, RetryAfter: 0, ResetAfter: time.Second},
				},
			},
		},
		{
			name: "keys_are_isolated",
			steps: []step{
				{
					key: "alpha", limit: isolatedLim, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 1, Remaining: 0, RetryAfter: 0, ResetAfter: 100 * time.Millisecond},
				},
				{
					key: "alpha", limit: isolatedLim, cost: 1,
					want: ratelimit.Decision{Allowed: false, Limit: 1, Remaining: 0, RetryAfter: 100 * time.Millisecond, ResetAfter: 100 * time.Millisecond},
				},
				{
					key: "beta", limit: isolatedLim, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 1, Remaining: 0, RetryAfter: 0, ResetAfter: 100 * time.Millisecond},
				},
			},
		},
		{
			name: "invalid_cost",
			steps: []step{
				{key: "k1", limit: tbRefill, cost: 0, wantErr: ratelimit.ErrInvalidCost},
				{key: "k1", limit: tbRefill, cost: -1, wantErr: ratelimit.ErrInvalidCost},
				{key: "k1", limit: tbRefill, cost: 3, wantErr: ratelimit.ErrInvalidCost},
			},
		},
		{
			name: "invalid_key",
			steps: []step{
				{key: "", limit: gcraSteady, cost: 1, wantErr: ratelimit.ErrInvalidKey},
				{key: strings.Repeat("a", ratelimit.MaxKeyLen+1), limit: gcraSteady, cost: 1, wantErr: ratelimit.ErrInvalidKey},
			},
		},
		{
			name: "invalid_limit",
			steps: []step{
				{key: "k1", limit: ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 0, Period: time.Second}, cost: 1, wantErr: ratelimit.ErrInvalidLimit},
				{key: "k1", limit: ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: 500 * time.Microsecond}, cost: 1, wantErr: ratelimit.ErrInvalidLimit},
				{key: "k1", limit: ratelimit.Limit{Algorithm: "unknown", Rate: 10, Period: time.Second}, cost: 1, wantErr: ratelimit.ErrInvalidLimit},
				{key: "k1", limit: ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 2000, Period: time.Millisecond}, cost: 1, wantErr: ratelimit.ErrInvalidLimit},
				{key: "k1", limit: ratelimit.Limit{Algorithm: ratelimit.SlidingWindow, Rate: 10, Period: time.Second, Burst: 5}, cost: 1, wantErr: ratelimit.ErrInvalidLimit},
			},
		},
		{
			name: "policy_change_resets_state",
			steps: []step{
				{
					key: "k1", limit: ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 1}, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 1, Remaining: 0, RetryAfter: 0, ResetAfter: 100 * time.Millisecond},
				},
				{
					key: "k1", limit: ratelimit.Limit{Algorithm: ratelimit.TokenBucket, Rate: 10, Period: time.Second, Burst: 1}, cost: 1,
					want: ratelimit.Decision{Allowed: false, Limit: 1, Remaining: 0, RetryAfter: 100 * time.Millisecond, ResetAfter: 100 * time.Millisecond},
				},
				{
					key: "k1", limit: tbBurst, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 3, Remaining: 2, RetryAfter: 0, ResetAfter: 100 * time.Millisecond},
				},
				{
					key: "k1", limit: gcraBurst, cost: 1,
					want: ratelimit.Decision{Allowed: true, Limit: 3, Remaining: 2, RetryAfter: 0, ResetAfter: 100 * time.Millisecond},
				},
			},
		},
		{
			name: "expired_key_is_fresh",
			steps: []step{
				{
					key: "k1", limit: swlExpiry, cost: 2,
					want: ratelimit.Decision{Allowed: true, Limit: 2, Remaining: 0, RetryAfter: 0, ResetAfter: time.Second},
				},
				{
					advance: 1050 * time.Millisecond, key: "k1", limit: swlExpiry, cost: 2,
					want: ratelimit.Decision{Allowed: true, Limit: 2, Remaining: 0, RetryAfter: 0, ResetAfter: time.Second},
				},
			},
		},
	}
}
