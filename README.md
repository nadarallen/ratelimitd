# ratelimitd

[![CI](https://github.com/nadarallen/ratelimitd/actions/workflows/ci.yml/badge.svg)](https://github.com/nadarallen/ratelimitd/actions/workflows/ci.yml)

A rate-limiting **library and service** for distributed Go systems: token bucket, GCRA and sliding-window-log
algorithms, an in-memory or Redis backend (atomic Lua scripts), and HTTP + gRPC APIs with Prometheus metrics.

**Status: MVP complete. No release published yet.**

The demo sends 120 requests to two servers that share one limit of 50. Together they allow exactly 50:

![Demo script output showing 50 allowed of 120 requests across two replicas](docs/images/demo.png)

More pictures: [Prometheus graph](#metrics), [load test](#benchmarks).

## The problem

Any public API needs to cap how often a client may call it: to stop abuse, protect downstream services and
share capacity fairly. Inside one process this is easy. Once a service runs as many replicas, the replicas must
agree on a shared count, or each one grants the full limit and the real limit becomes `limit × replicas`. Doing
that correctly needs atomic updates in a shared store, a careful choice of algorithm (fixed windows let clients
burst 2× at window edges) and a plan for what happens when the store is down.

## Who it is for

- **Go developers** who want a limiter to embed: `import "github.com/nadarallen/ratelimitd/ratelimit"`, pick an algorithm and a backend.
- **Platform teams** running several services that need one central limiter reachable over HTTP or gRPC.
- **Learners** comparing rate-limiting algorithms: the same conformance tests run against every algorithm and backend, and the
  benchmarks show what each costs.

## How it works

A service asks `ratelimitd` one question before it does any work: "may this client do this now?" The answer is yes or no, how many requests are left, and how long to wait.

```mermaid
flowchart LR
    A["Service A"] -->|"HTTP"| R1["ratelimitd<br/>replica 1"]
    B["Service B"] -->|"gRPC"| R2["ratelimitd<br/>replica 2"]
    R1 --> Redis[("Redis<br/>shared counts")]
    R2 --> Redis
    R1 --> P["Prometheus"]
    R2 --> P
    Go["Go program"] -->|"as a library"| Mem["In-memory<br/>limiter"]
```

1. **Ask.** A client sends a policy name, a key (for example `user:42`) and a cost, over HTTP or gRPC.
2. **Find the policy.** The limit comes from the server's YAML file. Clients only know its name, so they can't raise their own limit.
3. **Decide in one step.** The algorithm runs inside Redis as one Lua script that reads, decides and saves. No other request can come in between, so replicas can't both hand out the last place.
4. **Answer.** The reply says allowed or not, what remains and when to try again. Over HTTP, `Ratelimit-*` headers say the same.
5. **Handle trouble.** If Redis doesn't answer in time, the server's `on_backend_error` setting decides: let requests through or refuse them. Requests let through this way are marked `degraded`, and every failure is counted.
6. **Measure.** Every decision, error and delay is counted for Prometheus.

The three algorithms suit different needs:

| Algorithm | How to picture it | Good for |
|---|---|---|
| Token bucket | A bucket that refills steadily; every request takes a token | Short bursts with a steady average |
| GCRA | The same result, but it stores only one time per key | Many keys, little memory |
| Sliding-window log | A list of the times of recent requests | An exact "at most N per minute" |

| Part | What it does | Code |
|---|---|---|
| Library | Types, algorithms, memory and Redis backends | `ratelimit/` |
| Checker | Policies, what to do when Redis is down | `internal/service` |
| APIs | HTTP and gRPC, sign-in with a token | `internal/httpapi`, `internal/grpcapi`, `internal/auth` |
| Metrics | Prometheus counters | `internal/metrics` |
| Program | Start, settings, clean stop | `cmd/ratelimitd`, `internal/server`, `internal/config` |

See [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) for the algorithms (with formulas), the Redis data model, the API
contracts, error handling, the security model and the testing strategy.

## Features

- **Three algorithms** behind one `Limiter` interface:
  - *Token bucket*: steady refill with bursts.
  - *GCRA*: the same behaviour as a token bucket, stored as one timestamp per key.
  - *Sliding-window log*: exact "at most N in any rolling window", with no boundary bursts.
  - Every decision returns `allowed`, `remaining`, an exact `retry_after` and `reset_after`.
- **Two backends with identical semantics**, proven by one shared conformance test suite:
  - *In-memory*: sharded, TTL expiry, key cap.
  - *Redis*: one atomic Lua script call per decision, safe for many replicas sharing one Redis.
- **HTTP and gRPC APIs**: `POST /v1/check` and `ratelimitd.v1.RateLimitService/Check`, with `Ratelimit-*`
  headers, plus health checks. `POST /v1/check` returns HTTP 200 for both allowed and denied decisions, with `"allowed"` in the JSON body.
- **Server-side policies** in YAML. Clients name a policy, so they can't grant themselves bigger limits.
- **Fail-open or fail-closed** when the backend is unavailable. Degraded decisions are flagged and counted.
- **Prometheus metrics** for decisions, backend latency and errors, and request latency. Structured JSON logs.
- **Optional bearer-token auth**, with the token taken from the environment.
- **docker-compose** stack: Redis, two `ratelimitd` replicas and Prometheus.
- **k6 load tests**, including a check that two replicas together never exceed the limit.
- *Stretch (not built):* Envoy external rate-limit mode (`ShouldRateLimit`), NGINX `auth_request` integration, a Redis-clock
  mode, an admin API and hot reload.

## How it differs from existing tools

| Tool | Focus | ratelimitd |
|---|---|---|
| envoyproxy/ratelimit | Envoy's gRPC protocol only; fixed-window counters | Three algorithms, a plain HTTP/gRPC API for any client, Envoy mode as an add-on |
| Gubernator | Peer-to-peer distributed limiter, no external store | Shared Redis with atomic Lua scripts: simpler to run and reason about |
| go-redis/redis_rate | GCRA-on-Redis library | Library **and** service, more algorithms, an in-memory backend with the same semantics |

Details and reasoning: [`docs/decisions/0001-stack-and-architecture.md`](docs/decisions/0001-stack-and-architecture.md).

## Usage

Run the full stack (Redis, two replicas, Prometheus):

```sh
docker compose up --build
```

Run the demo script (starts the stack, fires a burst at both replicas, prints allowed/denied counts):

```sh
bash scripts/demo.sh
```

The picture at the top shows the output of one run. The split between the two replicas differs from run to run, while the total stays 50.

Check a request against the `api-default` policy:

```sh
curl -i -X POST localhost:8081/v1/check \
  -H 'Content-Type: application/json' \
  -d '{"policy":"api-default","key":"user:42","cost":1}'
```

Sample response:

```http
HTTP/1.1 200 OK
Content-Type: application/json
Ratelimit-Limit: 20
Ratelimit-Remaining: 19
Ratelimit-Reset: 1
Date: Sat, 26 Dec 2026 09:47:59 GMT
Content-Length: 100

{"allowed":true,"limit":20,"remaining":19,"retry_after_ms":0,"reset_after_ms":600,"degraded":false}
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

Run benchmarks and k6 load tests:

```sh
make bench
make loadtest
```

Policies are defined in `configs/ratelimitd.example.yaml`. Secrets (`RATELIMITD_REDIS_PASSWORD`,
`RATELIMITD_API_TOKEN`) come only from environment variables.

### Metrics

Prometheus is available at `http://localhost:9095` when running the Compose stack. Below is the graph for `sum by (result) (rate(ratelimitd_decisions_total[1m]))` over about 3 minutes of light test traffic to both replicas:

![Prometheus graph of ratelimitd_decisions_total rate by result](docs/images/prometheus.png)

## Benchmarks

Measured on one developer laptop (`Intel(R) Core(TM) i7-8550U CPU @ 1.80GHz`, Go `go1.27.5`, Redis 8.2), Docker on the same machine, one run. These numbers are not a capacity claim.

| Benchmark | ns/op | allocs/op |
|---|---|---|
| Memory / token bucket (single key) | 303.1 | 2 |
| Memory / GCRA (single key) | 307.2 | 2 |
| Memory / sliding-window log (single key) | 346.7 | 2 |
| Redis / GCRA (local) | 84,263 | 31 |

| k6 scenario | req/s | p50 | p99 | errors |
|---|---|---|---|---|
| HTTP check, 2 replicas + Redis | 2,000 | 0.60 ms | 6.26 ms | 0% |
| gRPC check, 2 replicas + Redis | 2,000 | 0.39 ms | 6.62 ms | 0% |

The distributed k6 test (`distributed.js`) fired 400 concurrent requests across both replicas and recorded 50 allowed total (27 on replica A, 23 on replica B, 0 degraded).

Output from the end of `loadtest/k6/distributed.js` showing 50 allowed (27 on A, 23 on B) and 0 degraded:

![k6 distributed load test output showing 50 allowed and 0 degraded](docs/images/k6-distributed.png)

## Security notes

- Bearer-token authentication is optional and off by default; set `RATELIMITD_API_TOKEN` to enable it.
- Ports in `docker-compose.yml` bind to `127.0.0.1` so the stack is not exposed on the network.
- Fail-open is the default: if Redis is unreachable, `ratelimitd` allows requests and sets `"degraded": true` in the response.

## Known limits

- HTTP 401 responses are not in the debug request log (auth wraps logging); they are counted in metrics.
- `go-redis` prints unstructured pool lines on stderr during an outage, bypassing the JSON logger.
- gRPC calls rejected before the interceptors (over 4 KiB, undecodable protobuf) are not in `request_duration`.
- Streaming RPCs have no auth interceptor; only exempt streams exist today.
- A caller deadline shorter than the Redis timeout means a hung backend is not counted for those calls.

## Project docs

- [`docs/REQUIREMENTS.md`](docs/REQUIREMENTS.md): MVP and stretch requirements with stable IDs
- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md): design and contracts
- [`docs/plans/IMPLEMENTATION_PLAN.md`](docs/plans/IMPLEMENTATION_PLAN.md): milestones, tasks and tests
- [`docs/decisions/`](docs/decisions/): architecture decision records

## License

[MIT](LICENSE) © 2026 Allen Nadar
