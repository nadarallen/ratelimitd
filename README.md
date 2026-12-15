# ratelimitd

A rate-limiting **library and service** for distributed Go systems: token bucket, GCRA and sliding-window-log
algorithms, an in-memory or Redis backend (atomic Lua scripts), and HTTP + gRPC APIs with Prometheus metrics.

**Status: architecture/planning — implementation in progress.**
Nothing below is built yet. Sections marked *planned* describe the intended behaviour.

## The problem

Any public API needs to cap how often a client may call it: to stop abuse, protect downstream services and
share capacity fairly. Inside one process this is easy. Once a service runs as many replicas, the replicas must
agree on a shared count, or each one grants the full limit and the real limit becomes `limit × replicas`. Doing
that correctly needs atomic updates in a shared store, a careful choice of algorithm (fixed windows let clients
burst 2× at window edges) and a plan for what happens when the store is down.

## Who it is for

- **Go developers** who want a well-tested limiter to embed: `import ".../ratelimit"`, pick an algorithm and a backend.
- **Platform teams** running several services that need one central limiter reachable over HTTP or gRPC.
- **Learners** comparing rate-limiting algorithms: the same tests run against every algorithm and backend, and the
  benchmarks show what each costs.

## Planned features

- **Three algorithms** behind one `Limiter` interface:
  - *Token bucket*: steady refill with bursts.
  - *GCRA*: the same behaviour as a token bucket, stored as one timestamp per key.
  - *Sliding-window log*: exact "at most N in any rolling window", with no boundary bursts.
  - Every decision returns `allowed`, `remaining`, an exact `retry_after` and `reset_after`.
- **Two backends with identical semantics**, proven by one shared conformance test suite:
  - *In-memory*: sharded, TTL expiry, key cap.
  - *Redis*: one atomic Lua script call per decision, safe for many replicas sharing one Redis.
- **HTTP and gRPC APIs**: `POST /v1/check` and `ratelimitd.v1.RateLimitService/Check`, with standard `RateLimit-*`
  and `Retry-After` headers, plus health checks.
- **Server-side policies** in YAML. Clients name a policy, so they can't grant themselves bigger limits.
- **Fail-open or fail-closed** when the backend is unavailable. Degraded decisions are flagged and counted.
- **Prometheus metrics** for decisions, backend latency and errors, and request latency. Structured JSON logs.
- **Optional bearer-token auth**, with the token taken from the environment.
- **docker-compose** stack: Redis, two `ratelimitd` replicas and Prometheus.
- **k6 load tests**, including a check that two replicas together never exceed the limit.
- *Stretch:* Envoy external rate-limit mode (`ShouldRateLimit`), NGINX `auth_request` integration, a Redis-clock
  mode, an admin API and hot reload.

## How it differs from existing tools

| Tool | Focus | ratelimitd |
|---|---|---|
| envoyproxy/ratelimit | Envoy's gRPC protocol only; fixed-window counters | Three algorithms, a plain HTTP/gRPC API for any client, Envoy mode as an add-on |
| Gubernator | Peer-to-peer distributed limiter, no external store | Shared Redis with atomic Lua scripts: simpler to run and reason about |
| go-redis/redis_rate | GCRA-on-Redis library | Library **and** service, more algorithms, an in-memory backend with the same semantics |

Details and reasoning: [`docs/decisions/0001-stack-and-architecture.md`](docs/decisions/0001-stack-and-architecture.md).

## Planned usage

> *Planned. These commands will work once the MVP milestones are complete.*

Run the full stack (Redis, two replicas, Prometheus):

```sh
docker compose up --build
```

Check a request against the `api-default` policy:

```sh
curl -X POST localhost:8081/v1/check \
  -H 'Content-Type: application/json' \
  -d '{"policy":"api-default","key":"user:42","cost":1}'
```

Response shape (from the API contract, not real output):

```json
{ "allowed": true, "limit": 20, "remaining": 19, "retry_after_ms": 0, "reset_after_ms": 600, "degraded": false }
```

Use it as a library:

```go
store := memory.New(memory.Options{})
defer store.Close()

limit := ratelimit.Limit{Algorithm: ratelimit.GCRA, Rate: 100, Period: time.Minute, Burst: 20}
d, err := store.Allow(ctx, "user:42", limit, 1)
if err != nil { /* invalid input or backend error */ }
if !d.Allowed {
    w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(d.RetryAfter.Seconds()))))
    w.WriteHeader(http.StatusTooManyRequests)
}
```

Policies are defined in `configs/ratelimitd.example.yaml`. Secrets (`RATELIMITD_REDIS_PASSWORD`,
`RATELIMITD_API_TOKEN`) come only from environment variables.

## Architecture

```
HTTP / gRPC clients ──► ratelimitd replicas ──► Checker (policies, fail mode, metrics) ──► Limiter
                                                                                           ├─ memory
                                                                                           └─ Redis (Lua, atomic)
```

See [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) for the algorithms (with formulas), the Redis data model, the API
contracts, error handling, the security model and the testing strategy.

## Benchmarks

> *To be filled in once built (milestone M8). Numbers will come from `go test -bench` and k6 runs, with the
> hardware and Go version listed. No numbers are claimed until they are measured.*

| Benchmark | ns/op | allocs/op |
|---|---|---|
| Memory / token bucket | — | — |
| Memory / GCRA | — | — |
| Memory / sliding-window log | — | — |
| Redis / GCRA (local) | — | — |

| k6 scenario | req/s | p50 | p99 | errors |
|---|---|---|---|---|
| HTTP check, 2 replicas + Redis | — | — | — | — |
| gRPC check, 2 replicas + Redis | — | — | — | — |

## Project docs

- [`docs/REQUIREMENTS.md`](docs/REQUIREMENTS.md): MVP and stretch requirements with stable IDs
- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md): design and contracts
- [`docs/plans/IMPLEMENTATION_PLAN.md`](docs/plans/IMPLEMENTATION_PLAN.md): milestones, tasks and tests
- [`docs/decisions/`](docs/decisions/): architecture decision records

## License

[MIT](LICENSE) © 2026 Allen Nadar
