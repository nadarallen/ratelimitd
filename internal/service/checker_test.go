package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

type stubLimiter struct {
	gotKey   string
	gotLimit ratelimit.Limit
	gotCost  int64
	dec      ratelimit.Decision
	err      error
}

func (s *stubLimiter) Allow(_ context.Context, key string, limit ratelimit.Limit, cost int64) (ratelimit.Decision, error) {
	s.gotKey = key
	s.gotLimit = limit
	s.gotCost = cost
	return s.dec, s.err
}

func (s *stubLimiter) Close() error { return nil }

func testPolicies() map[string]ratelimit.Limit {
	return map[string]ratelimit.Limit{
		"api-default": {
			Algorithm: ratelimit.GCRA,
			Rate:      10,
			Period:    time.Second,
			Burst:     20,
		},
	}
}

func TestCheckUnknownPolicy(t *testing.T) {
	c := NewChecker(testPolicies(), &stubLimiter{}, true)
	_, err := c.Check(context.Background(), CheckRequest{Policy: "missing", Key: "user:1"})
	if !errors.Is(err, ErrUnknownPolicy) {
		t.Fatalf("got err=%v, want ErrUnknownPolicy", err)
	}
}

func TestCheckDefaultsCostToOne(t *testing.T) {
	stub := &stubLimiter{
		dec: ratelimit.Decision{Allowed: true, Limit: 20, Remaining: 19},
	}
	c := NewChecker(testPolicies(), stub, true)
	res, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: "user:42", Cost: 0})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if stub.gotCost != 1 {
		t.Fatalf("gotCost = %d, want 1", stub.gotCost)
	}
	if !res.Allowed || res.Remaining != 19 {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestCheckNamespacesKey(t *testing.T) {
	stub := &stubLimiter{
		dec: ratelimit.Decision{Allowed: true, Limit: 20, Remaining: 19},
	}
	c := NewChecker(testPolicies(), stub, true)
	_, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: "user:42", Cost: 1})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if stub.gotKey != "api-default:user:42" {
		t.Fatalf("gotKey = %q, want %q", stub.gotKey, "api-default:user:42")
	}
}

func TestCheckFailOpen(t *testing.T) {
	stub := &stubLimiter{
		err: fmt.Errorf("%w: connection refused", ratelimit.ErrBackend),
	}
	c := NewChecker(testPolicies(), stub, true)
	res, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: "user:42", Cost: 1})
	if err != nil {
		t.Fatalf("expected nil error in fail-open mode, got %v", err)
	}
	if !res.Allowed || !res.Degraded || res.Remaining != -1 {
		t.Fatalf("got %+v, want Allowed=true Degraded=true Remaining=-1", res)
	}
}

func TestCheckFailClosed(t *testing.T) {
	stub := &stubLimiter{
		err: fmt.Errorf("%w: connection refused", ratelimit.ErrBackend),
	}
	c := NewChecker(testPolicies(), stub, false)
	_, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: "user:42", Cost: 1})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("got err=%v, want ErrUnavailable", err)
	}
}

func TestCheckInvalidCostPassesThrough(t *testing.T) {
	stub := &stubLimiter{
		err: fmt.Errorf("%w: cost out of range", ratelimit.ErrInvalidCost),
	}
	c := NewChecker(testPolicies(), stub, true)
	_, err := c.Check(context.Background(), CheckRequest{Policy: "api-default", Key: "user:42", Cost: -1})
	if !errors.Is(err, ratelimit.ErrInvalidCost) {
		t.Fatalf("got err=%v, want ErrInvalidCost", err)
	}
}
