// Package memory provides a sharded, concurrency-safe in-memory implementation
// of ratelimit.Limiter with TTL expiration and a bounded key cap.
package memory

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nadarallen/ratelimitd/clock"
	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/nadarallen/ratelimitd/ratelimit/algo"
)

const (
	defaultShards        = 64
	defaultMaxKeys       = 1_000_000
	defaultSweepInterval = time.Minute
	fnvOffset64          = 14695981039346656037
	fnvPrime64           = 1099511628211
)

var _ ratelimit.Limiter = (*Store)(nil)

// Options configures an in-memory rate-limiter Store.
type Options struct {
	// Shards is the number of lock shards (default 64 when <= 0; non-powers of
	// two are rounded up to the next power of two).
	Shards int
	// MaxKeys caps the total number of tracked keys across all shards.
	// Zero defaults to 1,000,000; negative values mean unlimited.
	MaxKeys int
	// SweepInterval controls how often the background janitor removes expired
	// entries. Zero defaults to 1m; negative values disable the background janitor.
	SweepInterval time.Duration
	// Clock supplies the current time (default clock.Real()).
	Clock clock.Clock
}

// Store is a sharded in-memory ratelimit.Limiter.
type Store struct {
	shards   []*shard
	mask     uint64
	maxKeys  int64
	keyCount atomic.Int64
	clk      clock.Clock

	closed   atomic.Bool
	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
}

// New constructs an in-memory Store with the provided options. Callers should
// call Close when done to stop the background janitor (enabled unless
// SweepInterval < 0).
func New(opts Options) *Store {
	numShards := opts.Shards
	if numShards <= 0 {
		numShards = defaultShards
	} else {
		numShards = nextPowerOfTwo(numShards)
	}

	clk := opts.Clock
	if clk == nil {
		clk = clock.Real()
	}

	shards := make([]*shard, numShards)
	for i := range shards {
		shards[i] = newShard()
	}

	var maxKeys int64
	switch {
	case opts.MaxKeys == 0:
		maxKeys = defaultMaxKeys
	case opts.MaxKeys > 0:
		maxKeys = int64(opts.MaxKeys)
	}

	sweepInterval := opts.SweepInterval
	if sweepInterval == 0 {
		sweepInterval = defaultSweepInterval
	}

	s := &Store{
		shards:  shards,
		mask:    uint64(numShards - 1),
		maxKeys: maxKeys,
		clk:     clk,
	}

	if sweepInterval > 0 {
		s.stopCh = make(chan struct{})
		s.doneCh = make(chan struct{})
		go s.runJanitor(sweepInterval)
	}

	return s
}

func (s *Store) runJanitor(interval time.Duration) {
	defer close(s.doneCh)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.Sweep()
		case <-s.stopCh:
			return
		}
	}
}

// Allow atomically checks and consumes cost units for key under limit.
func (s *Store) Allow(ctx context.Context, key string, limit ratelimit.Limit, cost int64) (ratelimit.Decision, error) {
	if s.closed.Load() {
		return ratelimit.Decision{}, fmt.Errorf("%w: store is closed", ratelimit.ErrBackend)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return ratelimit.Decision{}, fmt.Errorf("%w: %w", ratelimit.ErrBackend, err)
		}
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

	nowUs := s.clk.Now().UnixMicro()
	lh := hashLimit(limit)
	sh := s.shards[fnv64aString(key)&s.mask]

	sh.mu.Lock()
	defer sh.mu.Unlock()

	if s.closed.Load() {
		return ratelimit.Decision{}, fmt.Errorf("%w: store is closed", ratelimit.ErrBackend)
	}

	e, exists := sh.items[key]
	if exists && nowUs >= e.expiresAt {
		delete(sh.items, key)
		s.keyCount.Add(-1)
		e = nil
		exists = false
	}

	if !exists {
		if err := s.reserveKeySlot(sh, nowUs); err != nil {
			return ratelimit.Decision{}, err
		}
	} else if e.algo != limit.Algorithm || e.limitHash != lh {
		// Policy changed for this key: reset to fresh state while keeping slot.
		e = nil
	}

	state, dec, ttlUs := applyAlgorithm(e, nowUs, limit, cost)
	sh.items[key] = &entry{
		algo:      limit.Algorithm,
		limitHash: lh,
		state:     state,
		expiresAt: nowUs + ttlUs,
	}
	return dec, nil
}

func (s *Store) reserveKeySlot(sh *shard, nowUs int64) error {
	if s.maxKeys <= 0 {
		s.keyCount.Add(1)
		return nil
	}

	for {
		cur := s.keyCount.Load()
		if cur >= s.maxKeys {
			if removed := sh.sweepLocked(nowUs); removed > 0 {
				s.keyCount.Add(-int64(removed))
				continue
			}
			return fmt.Errorf("%w: max keys %d reached", ratelimit.ErrCapacity, s.maxKeys)
		}
		if s.keyCount.CompareAndSwap(cur, cur+1) {
			return nil
		}
	}
}

func applyAlgorithm(e *entry, nowUs int64, limit ratelimit.Limit, cost int64) (any, ratelimit.Decision, int64) {
	switch limit.Algorithm {
	case ratelimit.TokenBucket:
		var st *algo.TokenBucketState
		if e != nil {
			v := e.state.(algo.TokenBucketState)
			st = &v
		}
		return algo.TokenBucket(st, nowUs, limit, cost)
	case ratelimit.GCRA:
		var st *algo.GCRAState
		if e != nil {
			v := e.state.(algo.GCRAState)
			st = &v
		}
		return algo.GCRA(st, nowUs, limit, cost)
	case ratelimit.SlidingWindow:
		var st *algo.SlidingLogState
		if e != nil {
			v := e.state.(algo.SlidingLogState)
			st = &v
		}
		return algo.SlidingLog(st, nowUs, limit, cost)
	default:
		// Unreachable after limit.Validate().
		return nil, ratelimit.Decision{}, 0
	}
}

// Sweep removes all expired entries across all shards and returns the count removed.
func (s *Store) Sweep() int {
	nowUs := s.clk.Now().UnixMicro()
	total := 0
	for _, sh := range s.shards {
		sh.mu.Lock()
		removed := sh.sweepLocked(nowUs)
		if removed > 0 {
			s.keyCount.Add(-int64(removed))
			total += removed
		}
		sh.mu.Unlock()
	}
	return total
}

// Len returns the current number of entries stored across all shards.
func (s *Store) Len() int {
	return int(s.keyCount.Load())
}

// Close stops the background janitor (if running) and rejects subsequent Allow
// calls. Close is idempotent.
func (s *Store) Close() error {
	s.closed.Store(true)
	s.stopOnce.Do(func() {
		if s.stopCh != nil {
			close(s.stopCh)
			<-s.doneCh
		}
	})
	return nil
}

func nextPowerOfTwo(n int) int {
	if n <= 1 {
		return 1
	}
	p := 1
	for p < n && p < (1<<30) {
		p <<= 1
	}
	return p
}

func fnv64aString(s string) uint64 {
	h := uint64(fnvOffset64)
	for i := range len(s) {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	return h
}

func hashLimit(l ratelimit.Limit) uint64 {
	var buf [24]byte
	binary.LittleEndian.PutUint64(buf[0:8], uint64(l.Rate))                   //nolint:gosec // validated Rate > 0
	binary.LittleEndian.PutUint64(buf[8:16], uint64(l.Period.Microseconds())) //nolint:gosec // validated Period >= 1ms
	binary.LittleEndian.PutUint64(buf[16:24], uint64(l.Burst))                //nolint:gosec // validated Burst >= 0
	h := uint64(fnvOffset64)
	for _, b := range buf {
		h ^= uint64(b)
		h *= fnvPrime64
	}
	return h
}
