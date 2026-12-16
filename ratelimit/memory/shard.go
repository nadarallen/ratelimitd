package memory

import (
	"sync"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

type entry struct {
	algo      ratelimit.Algorithm
	limitHash uint64
	state     any
	expiresAt int64 // Unix microseconds
}

type shard struct {
	mu    sync.Mutex
	items map[string]*entry
}

func newShard() *shard {
	return &shard{
		items: make(map[string]*entry),
	}
}

func (sh *shard) sweepLocked(nowUs int64) int {
	removed := 0
	for k, e := range sh.items {
		if nowUs >= e.expiresAt {
			delete(sh.items, k)
			removed++
		}
	}
	return removed
}
