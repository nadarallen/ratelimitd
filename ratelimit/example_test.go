package ratelimit_test

import (
	"context"
	"fmt"
	"time"

	"github.com/nadarallen/ratelimitd/clock"
	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/nadarallen/ratelimitd/ratelimit/memory"
)

func ExampleLimiter() {
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	var limiter ratelimit.Limiter = memory.New(memory.Options{Clock: clk})
	defer func() { _ = limiter.Close() }()

	limit := ratelimit.Limit{
		Algorithm: ratelimit.GCRA,
		Rate:      2,
		Period:    time.Second,
		Burst:     2,
	}

	ctx := context.Background()
	d1, _ := limiter.Allow(ctx, "user:42", limit, 1)
	d2, _ := limiter.Allow(ctx, "user:42", limit, 1)
	d3, _ := limiter.Allow(ctx, "user:42", limit, 1)

	fmt.Println(d1.Allowed, d2.Allowed, d3.Allowed)
	// Output: true true false
}
