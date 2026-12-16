package redisstore

import (
	"context"
	"embed"
	"fmt"

	"github.com/redis/go-redis/v9"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

//go:embed scripts/*.lua
var scriptFS embed.FS

type scriptSet struct {
	tokenBucket *redis.Script
	gcra        *redis.Script
	slidingLog  *redis.Script
}

func loadScripts(ctx context.Context, client redis.UniversalClient) (scriptSet, error) {
	tbSrc, err := scriptFS.ReadFile("scripts/tokenbucket.lua")
	if err != nil {
		return scriptSet{}, fmt.Errorf("read tokenbucket script: %w", err)
	}
	gcraSrc, err := scriptFS.ReadFile("scripts/gcra.lua")
	if err != nil {
		return scriptSet{}, fmt.Errorf("read gcra script: %w", err)
	}
	swlSrc, err := scriptFS.ReadFile("scripts/slidinglog.lua")
	if err != nil {
		return scriptSet{}, fmt.Errorf("read slidinglog script: %w", err)
	}

	set := scriptSet{
		tokenBucket: redis.NewScript(string(tbSrc)),
		gcra:        redis.NewScript(string(gcraSrc)),
		slidingLog:  redis.NewScript(string(swlSrc)),
	}

	entries := []struct {
		name   string
		script *redis.Script
	}{
		{name: "tokenbucket", script: set.tokenBucket},
		{name: "gcra", script: set.gcra},
		{name: "slidinglog", script: set.slidingLog},
	}
	for _, item := range entries {
		if err := item.script.Load(ctx, client).Err(); err != nil {
			return scriptSet{}, fmt.Errorf("%w: script load %s: %w", ratelimit.ErrBackend, item.name, err)
		}
	}
	return set, nil
}
