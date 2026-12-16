// Package redisstore provides a Redis-backed ratelimit.Limiter executing
// single-key atomic Lua scripts via EVALSHA.
package redisstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/nadarallen/ratelimitd/clock"
	"github.com/nadarallen/ratelimitd/ratelimit"
)

const (
	defaultKeyPrefix   = "rld"
	defaultTimeout     = 50 * time.Millisecond
	defaultLoadTimeout = 5 * time.Second
)

var _ ratelimit.Limiter = (*Store)(nil)

// Options configures a Redis-backed Store.
type Options struct {
	// Client is the Redis client used for script loading and execution (required).
	// Enable ContextTimeoutEnabled on the client so per-call Timeout bounds socket I/O.
	Client redis.UniversalClient
	// KeyPrefix namespaces all Redis keys created by this store (default "rld").
	KeyPrefix string
	// Timeout bounds each Redis operation (default 50ms).
	Timeout time.Duration
	// Clock supplies the current timestamp passed to Lua scripts (default clock.Real()).
	Clock clock.Clock
}

// Store is a Redis-backed ratelimit.Limiter.
type Store struct {
	client  redis.UniversalClient
	prefix  string
	timeout time.Duration
	clk     clock.Clock
	scripts scriptSet
	closed  atomic.Bool
}

// New constructs a Store and eagerly loads its Lua scripts into Redis via SCRIPT LOAD.
func New(opts Options) (*Store, error) {
	if err := checkClientOptions(opts.Client); err != nil {
		return nil, err
	}
	prefix := opts.KeyPrefix
	if prefix == "" {
		prefix = defaultKeyPrefix
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	clk := opts.Clock
	if clk == nil {
		clk = clock.Real()
	}

	// Startup dial + three sequential SCRIPT LOADs need a larger budget than per-call Timeout.
	ctx, cancel := context.WithTimeout(context.Background(), max(timeout, defaultLoadTimeout))
	defer cancel()

	scripts, err := loadScripts(ctx, opts.Client)
	if err != nil {
		return nil, err
	}

	return &Store{
		client:  opts.Client,
		prefix:  prefix,
		timeout: timeout,
		clk:     clk,
		scripts: scripts,
	}, nil
}

func checkClientOptions(client redis.UniversalClient) error {
	if client == nil {
		return errors.New("redisstore: client is required")
	}
	var enabled bool
	switch c := client.(type) {
	case *redis.Client:
		if c == nil {
			return errors.New("redisstore: client is required")
		}
		enabled = c.Options().ContextTimeoutEnabled
	case *redis.ClusterClient:
		if c == nil {
			return errors.New("redisstore: client is required")
		}
		enabled = c.Options().ContextTimeoutEnabled
	case *redis.Ring:
		if c == nil {
			return errors.New("redisstore: client is required")
		}
		enabled = c.Options().ContextTimeoutEnabled
	default:
		return nil
	}
	if !enabled {
		return errors.New("redisstore: client must have ContextTimeoutEnabled set")
	}
	return nil
}

// Ping verifies Redis connectivity within the configured Timeout.
func (s *Store) Ping(ctx context.Context) error {
	if s.closed.Load() {
		return fmt.Errorf("%w: store is closed", ratelimit.ErrBackend)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	if err := s.client.Ping(callCtx).Err(); err != nil {
		return fmt.Errorf("%w: %w", ratelimit.ErrBackend, err)
	}
	return nil
}

// Allow atomically checks and consumes cost units for key under limit in Redis.
func (s *Store) Allow(ctx context.Context, key string, limit ratelimit.Limit, cost int64) (ratelimit.Decision, error) {
	if s.closed.Load() {
		return ratelimit.Decision{}, fmt.Errorf("%w: store is closed", ratelimit.ErrBackend)
	}
	if ctx == nil {
		ctx = context.Background()
	} else if err := ctx.Err(); err != nil {
		return ratelimit.Decision{}, fmt.Errorf("%w: %w", ratelimit.ErrBackend, err)
	}
	if err := ratelimit.ValidateKey(key); err != nil {
		return ratelimit.Decision{}, err
	}
	if err := limit.Validate(); err != nil {
		return ratelimit.Decision{}, err
	}
	if err := limit.ValidateCost(cost); err != nil {
		return ratelimit.Decision{}, err
	}

	redisKey, script, err := s.targetFor(limit, key)
	if err != nil {
		return ratelimit.Decision{}, err
	}

	nowUs := s.clk.Now().UnixMicro()
	periodUs := limit.Period.Microseconds()
	burst := limit.EffectiveBurst()

	var args []any
	if limit.Algorithm == ratelimit.SlidingWindow {
		args = []any{nowUs, limit.Rate, periodUs, burst, cost, newNonce()}
	} else {
		args = []any{nowUs, limit.Rate, periodUs, burst, cost}
	}

	callCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	res, err := script.Run(callCtx, s.client, []string{redisKey}, args...).Slice()
	if err != nil {
		return ratelimit.Decision{}, fmt.Errorf("%w: %w", ratelimit.ErrBackend, err)
	}

	allowed, remaining, retryAfterUs, resetAfterUs, err := parseScriptResult(res)
	if err != nil {
		return ratelimit.Decision{}, fmt.Errorf("%w: %w", ratelimit.ErrBackend, err)
	}

	return ratelimit.Decision{
		Allowed:    allowed == 1,
		Limit:      limit.Capacity(),
		Remaining:  remaining,
		RetryAfter: time.Duration(retryAfterUs) * time.Microsecond,
		ResetAfter: time.Duration(resetAfterUs) * time.Microsecond,
	}, nil
}

// Close marks the store as closed without closing the caller-supplied Redis client.
func (s *Store) Close() error {
	s.closed.Store(true)
	return nil
}

func (s *Store) targetFor(limit ratelimit.Limit, key string) (string, *redis.Script, error) {
	tag, script, err := s.algorithmScript(limit.Algorithm)
	if err != nil {
		return "", nil, err
	}
	return s.keyFor(tag, limit, key), script, nil
}

func (s *Store) algorithmScript(alg ratelimit.Algorithm) (string, *redis.Script, error) {
	switch alg {
	case ratelimit.TokenBucket:
		return "tb", s.scripts.tokenBucket, nil
	case ratelimit.GCRA:
		return "gcra", s.scripts.gcra, nil
	case ratelimit.SlidingWindow:
		return "swl", s.scripts.slidingLog, nil
	default:
		return "", nil, fmt.Errorf("%w: unknown algorithm %q", ratelimit.ErrInvalidLimit, alg)
	}
}

func (s *Store) keyFor(tag string, limit ratelimit.Limit, key string) string {
	lh := fmt.Sprintf("%016x", ratelimit.LimitHash(limit))[:8]
	return fmt.Sprintf("%s:v1:%s:%s:%s", s.prefix, tag, lh, key)
}

func newNonce() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func parseScriptResult(res []any) (allowed, remaining, retryAfterUs, resetAfterUs int64, err error) {
	if len(res) != 4 {
		return 0, 0, 0, 0, fmt.Errorf("unexpected script reply length %d", len(res))
	}
	vals := make([]int64, 4)
	for i, raw := range res {
		v, ok := toInt64(raw)
		if !ok {
			return 0, 0, 0, 0, fmt.Errorf("unexpected script reply element %d type %T", i, raw)
		}
		vals[i] = v
	}
	return vals[0], vals[1], vals[2], vals[3], nil
}

func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case uint64:
		if n > 1<<63-1 {
			return 0, false
		}
		return int64(n), true
	default:
		return 0, false
	}
}
