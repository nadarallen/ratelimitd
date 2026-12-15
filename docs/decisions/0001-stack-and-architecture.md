# 0001 — Stack and architecture

- **Status:** Accepted
- **Date:** 2026-12-15

## Context

ratelimitd is a rate limiter that must work both as an embeddable Go library and as a standalone service
shared by many replicas of other services. It must offer three algorithms (token bucket, GCRA,
sliding-window log), two backends (in-memory, Redis), HTTP and gRPC APIs, Prometheus metrics, a
docker-compose stack and load tests. Constraints: one part-time developer, an MVP in 2–3 weeks,
$0 budget (free/open-source only, no card-gated services).

## Prior art and how this project differs

| Project | What it is | Difference from ratelimitd |
|---|---|---|
| [envoyproxy/ratelimit](https://github.com/envoyproxy/ratelimit) | Go reference implementation of Envoy's rate-limit service; Redis or Memcached; fixed-window counters configured by descriptors. | Only Envoy's gRPC API and a fixed-window algorithm. ratelimitd offers three algorithms with exact retry-after times, a plain HTTP/gRPC API for any client, and an Envoy-compatible mode as an extra (ST-01). |
| [Gubernator](https://github.com/gubernator-io/gubernator) (originally Mailgun) | Distributed rate-limit service in Go; peers coordinate among themselves; no external store. | Peer-to-peer ownership is powerful but complex. ratelimitd deliberately uses a shared Redis with atomic Lua scripts: simpler to operate and reason about, and the trade-off is documented. |
| [go-redis/redis_rate](https://github.com/go-redis/redis_rate) | Go library: GCRA in a Redis Lua script. | A library only, GCRA only, Redis only. ratelimitd adds more algorithms, an in-memory backend with identical semantics (conformance-tested), and a network service. |

The project is not trying to beat these tools in production. Its value is a clean, well-tested
implementation that shows the trade-offs between algorithms and backends, with measured numbers.

## Decision

### Language and runtime
- **Go** (the `go` directive in `go.mod` is set to the current stable release at implementation time;
  CI reads it with `go-version-file`). Standard library first.

### Dependencies (complete list for the MVP)
| Need | Choice | Why | Rejected alternative |
|---|---|---|---|
| Redis client | `github.com/redis/go-redis/v9` | Official client; `redis.NewScript` does `EVALSHA` with `EVAL` fallback. | `rueidis`: faster, but a less familiar API; speed is not the bottleneck here. |
| Redis unit tests | `github.com/alicebob/miniredis/v2` | In-process Redis with Lua support; fast, no Docker. | Mocks: would not execute the Lua. |
| Redis integration tests | `github.com/testcontainers/testcontainers-go` (+ `modules/redis`) | Real Redis in CI; free on GitHub-hosted runners. | docker-compose in CI: harder to drive from `go test`. |
| gRPC | `google.golang.org/grpc`, `google.golang.org/protobuf` | Standard; the Envoy RLS proto types (`github.com/envoyproxy/go-control-plane`, stretch) are grpc-go stubs, so one gRPC server can host both services. | ConnectRPC: nicer HTTP story, but Envoy's generated stubs target grpc-go. |
| Proto tooling | `buf` CLI (lint, breaking) + local `protoc-gen-go`/`protoc-gen-go-grpc`; generated code **committed** under `gen/` | Building needs no codegen tooling; no account needed. | `protoc` by hand: more friction. |
| HTTP | `net/http` with Go 1.22+ pattern routing; hand-written JSON | One endpoint does not justify a framework or grpc-gateway. | grpc-gateway: extra codegen and annotations for one route. |
| Metrics | `github.com/prometheus/client_golang` | De-facto standard. | OpenTelemetry metrics: heavier; can be added later. |
| Config | `go.yaml.in/yaml/v3` (YAML file) + env-var overrides | Readable policy files; secrets stay in env. | Viper: much larger than needed. |
| Logging | `log/slog` (stdlib) | Structured, zero deps. | zap/zerolog: unnecessary. |
| Clock | own `clock` package (interface + fake) | 30 lines; avoids a dependency. | `benbjohnson/clock`: archived. |
| Load test | **k6** (Grafana, AGPL, free) | Scripts in JS, built-in HTTP **and** gRPC, thresholds and JSON summaries. | vegeta: HTTP only. |
| Lint | `golangci-lint` | Standard aggregate linter. | — |

### Architecture choices
1. **Library first.** The `ratelimit` package and its backends are importable on their own; the service
   (`cmd/ratelimitd`, `internal/...`) is a thin layer over them.
2. **Pure algorithm core.** Each algorithm is a pure function `(state, now, limit, cost) → (state, decision)`
   in `ratelimit/algo`. The memory backend calls it under a shard lock; the Redis backend runs a Lua port.
   One conformance suite (`ratelimit/ratelimittest`) runs the same table against both, so the Lua cannot drift.
3. **Time is an input.** The caller's `clock.Clock` provides `now` (microseconds) and passes it to the Lua
   script as an argument. This makes Redis tests deterministic. The cost is sensitivity to clock skew
   between replicas; NTP keeps it to milliseconds, which is acceptable for the MVP. ST-03 adds a
   Redis-`TIME` mode that removes it.
4. **Server-side policies.** Clients name a policy; they cannot choose limits. This bounds memory use and
   prevents a client from granting itself a larger limit.
5. **Fail-open by default** with a per-deployment switch, because a rate limiter outage should not
   usually take the protected API down with it. Degraded decisions are flagged and counted.
6. **Single-key Lua scripts.** Each script touches exactly one key, so it is Redis-Cluster-safe by design
   (ST-08 only needs the cluster client and tests).

### CI and hosting
- **GitHub Actions** (free for public repos): lint, `go test -race`, integration tests with testcontainers,
  buf lint, generated-code drift check, Docker build, gitleaks secret scan.
- **Container registry:** GitHub Container Registry (free for public images), pushed on version tags.
- **Demo deployment (stretch, ST-06):** Render's free web service tier (Docker, sleeps after 15 min idle).
  Render states no card is needed, but users report a card prompt for fraud checks; if one appears, skip
  the deployment. Fly.io is not used: its free allowances ended for new accounts. The primary demo is
  local: `docker compose up` plus recorded screenshots.

## Consequences
- Positive: a small dependency set; deterministic tests; identical semantics across backends; the
  service scales horizontally behind one Redis.
- Negative: Redis is a single point of failure and a network hop per decision (mitigated by fail-open and
  timeouts; a local near-cache is out of scope). The sliding-window log costs O(limit) memory per key, so
  its `Rate` is capped at 10 000.
- Follow-ups: ST-01 (Envoy mode) adds `go-control-plane` as a dependency.
