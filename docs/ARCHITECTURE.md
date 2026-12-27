# Architecture — ratelimitd

Status: design complete, implementation pending. Decisions and their reasons: `docs/decisions/0001-stack-and-architecture.md`.
Requirement IDs (`FR-*`, `NFR-*`, `ST-*`) refer to `docs/REQUIREMENTS.md`.

## 1. Overview

```
                 ┌────────────── ratelimitd (N replicas) ──────────────┐
 HTTP client ──► │ internal/httpapi ─┐                                 │
                 │                   ├─► internal/service.Checker ──►  │──► ratelimit.Limiter
 gRPC client ──► │ internal/grpcapi ─┘      (policies, fail mode,      │      ├─ ratelimit/memory  (in-process)
 Envoy (S1)  ──► │ internal/envoyrls ┘       auth, metrics)            │      └─ ratelimit/redisstore ──► Redis
                 │ /metrics /healthz /readyz                           │           (one Lua call per decision)
                 └─────────────────────────────────────────────────────┘
 Go program ───────────────────────────────────────────────────────────────► ratelimit.Limiter (library use)
```

Two ways to use it:
1. **Library:** `import "github.com/nadarallen/ratelimitd/ratelimit"` and pick a backend.
2. **Service:** run `ratelimitd`; clients call `check` over HTTP or gRPC with a policy name and a key.

## 2. Components

| Package | Responsibility | Depends on |
|---|---|---|
| `clock` | `Clock` interface, `Real()`, `Fake` with `Advance`/`Set`. | stdlib |
| `ratelimit` | Public types (`Algorithm`, `Limit`, `Decision`), `Limiter` interface, validation, errors. | `clock` |
| `ratelimit/algo` | Pure algorithm functions and their state structs. No I/O, no locks. | `ratelimit` |
| `ratelimit/memory` | Sharded in-memory `Limiter` with TTL expiry and key cap. | `algo`, `clock` |
| `ratelimit/redisstore` | Redis `Limiter`; embeds Lua scripts; one `EVALSHA` per call. | `go-redis`, `clock` |
| `ratelimit/ratelimittest` | Backend-agnostic conformance suite: `Run(t, factory)`. | `ratelimit`, `clock` |
| `internal/config` | Load + validate YAML config; env overrides. | `yaml` |
| `internal/service` | `Checker`: resolve policy → call `Limiter` → apply fail mode → record metrics. | `ratelimit`, `metrics` |
| `internal/metrics` | Prometheus collectors, registered on a private registry. | `client_golang` |
| `internal/auth` | Constant-time bearer-token check for HTTP middleware and a gRPC interceptor. | stdlib |
| `internal/httpapi` | `net/http` handlers, JSON codec, headers, middleware (auth, body limit, metrics, recover). | `service`, `auth` |
| `internal/grpcapi` | gRPC server implementing `ratelimitd.v1.RateLimitService` + health service. | `gen/`, `service` |
| `internal/server` | Wires everything, runs HTTP and gRPC listeners, graceful shutdown. | all of the above |
| `cmd/ratelimitd` | `main`: flags, logger, signal handling. | `server` |
| `internal/envoyrls` (S1) | Envoy `ShouldRateLimit` adapter onto `Checker`. | `go-control-plane` |

## 3. Core types and interfaces (package `ratelimit`)

```go
type Algorithm string

const (
    TokenBucket   Algorithm = "token_bucket"
    GCRA          Algorithm = "gcra"
    SlidingWindow Algorithm = "sliding_window_log"
)

// Limit: at most Rate units per Period, with up to Burst units at once.
type Limit struct {
    Algorithm Algorithm
    Rate      int64         // > 0
    Period    time.Duration // 1ms <= Period <= MaxPeriod
    Burst     int64         // 0 means Burst = Rate. Ignored (must be 0 or == Rate) for SlidingWindow.
}

func (l Limit) Validate() error        // returns ErrInvalidLimit; enforces B*T <= MaxResetMicros, and Rate <= Period_µs for GCRA
func (l Limit) EffectiveBurst() int64  // Burst, or Rate if Burst == 0

type Decision struct {
    Allowed    bool
    Limit      int64         // EffectiveBurst() for TB/GCRA, Rate for SlidingWindow
    Remaining  int64         // units still available right now, >= 0
    RetryAfter time.Duration // 0 if Allowed; otherwise wait until this request would be allowed
    ResetAfter time.Duration // time until the key is back to full capacity
}

type Limiter interface {
    // Allow atomically checks and, if allowed, consumes cost units for key.
    // cost must be >= 1 and <= the limit's capacity, otherwise ErrInvalidCost.
    Allow(ctx context.Context, key string, limit Limit, cost int64) (Decision, error)
    Close() error
}

var (
    ErrInvalidLimit = errors.New("ratelimit: invalid limit")
    ErrInvalidCost  = errors.New("ratelimit: invalid cost")
    ErrInvalidKey   = errors.New("ratelimit: invalid key")   // empty or > 256 bytes
    ErrCapacity     = errors.New("ratelimit: store at capacity")
    ErrBackend      = errors.New("ratelimit: backend error") // wraps Redis/network errors
)

const MaxKeyLen = 256
const MaxSlidingWindowRate = 10_000
const MaxPeriod = 365 * 24 * time.Hour
const MaxResetMicros = 1 << 52 // ~142 years; keeps Duration ns and IEEE-754/Lua doubles exact
```

## 4. Algorithms

All times are **integer microseconds** (`now = clock.Now().UnixMicro()`), in Go and Lua alike, so both backends
round identically. Durations in `Decision` are microsecond-exact; tests compare them exactly.

Let `B = EffectiveBurst()`, `T = ceil(Period_µs / Rate)` in µs (`(Period_µs + Rate - 1) / Rate`, minimum 1). `Validate()` enforces `Period <= MaxPeriod` (365 days) and `B * T <= MaxResetMicros` (2^52 µs) so nanosecond `Decision` durations cannot overflow `int64` and IEEE-754 / Lua 5.1 doubles remain exact. For `GCRA`, `Validate()` additionally rejects `Rate > Period_µs` (so `T` never clamps below 1 µs and silently throttles the rate); `TokenBucket` permits `Rate > Period_µs` because it refills continuously in `float64` rather than using `T` (its `ResetAfter` uses `r = Rate / Period_µs` directly, and `B <= MaxResetMicros` preserves exact float tokens and duration bounds).

### 4.1 Token bucket — state `{tokens float64, last int64}` (`algo.TokenBucket`)
```
refill per µs  r = Rate / Period_µs
if no state:   tokens = B, last = now
elapsed = max(0, now - last)
tokens  = min(B, tokens + elapsed * r);  last = max(last, now)
if tokens >= cost:  tokens -= cost; allowed
                    RetryAfter = 0
else:               denied (state saved with refilled tokens, nothing consumed)
                    RetryAfter = ceil((cost - tokens) / r)
Remaining  = floor(tokens)
ResetAfter = ceil((B - tokens) / r)
TTL        = ResetAfter (+1 ms), after which a missing key ≡ full bucket
```
Notes:
- Compute `tokens + float64(elapsed * r)` with separate product and sum roundings (no FMA fusion in Go) so IEEE-754 results match Redis Lua bit-for-bit.
- After `ceil((target - tokens) / r)` for `RetryAfter` and `ResetAfter`, increment by 1 µs **while** `tokens + float64(wait * r) < target` (a loop, not a single check) so float rounding never leaves `RetryAfter` or `ResetAfter` 1 µs short.
- Backwards clock step (`now < last`): `last` stays at `max(last, now)` and `elapsed` is 0, so no tokens are double-credited; `RetryAfter` and `ResetAfter` are measured from `last` (not `now`), so a retry at `now + RetryAfter` while the clock remains behind `last` stays denied until `last + RetryAfter`. Keys expire at `now + ResetAfter + 1 ms`, so after a backwards clock step they may expire early (and Redis `PEXPIRE` millisecond rounding can keep a key alive up to ~2 ms longer than memory).

### 4.2 GCRA — state `{tat int64}` (`algo.GCRA`)
Generic Cell Rate Algorithm (virtual scheduling). Same observable behaviour as the token bucket with
capacity `B` and rate `1/T`, stored as one integer.
```
tat         = max(stored_tat or now, now)
increment   = T * cost
burstOffset = T * B
newTat      = tat + increment
allowAt     = newTat - burstOffset
diff        = now - allowAt
if diff >= 0: allowed; store newTat; Remaining = floor(diff / T); ResetAfter = newTat - now
else:         denied;  keep tat;     Remaining = floor(max(0, now - (tat - burstOffset)) / T)
              RetryAfter = -diff; ResetAfter = tat - now
TTL = ResetAfter (+1 ms)
```
Property (tested): for `Period` divisible by `Rate`, GCRA and the token bucket return identical
`Allowed`/`Remaining` sequences for the same request schedule. When `Rate` does not divide `Period_µs`, GCRA rounds the effective rate down to `1/T` (relative error `< 1/T`) so it never exceeds `burst + rate` in any `Period`, while `TokenBucket` keeps the exact rate.
Note: in IEEE-754 float64 (Lua), compute `diff = (now - tat) + (burstOffset - increment)` and evaluate `newTat = tat + increment` only on the allowed path (`diff >= 0`) so intermediate values stay within `now + B*T <= 2^53`.

### 4.3 Sliding-window log — state `[]int64` sorted timestamps (`algo.SlidingLog`)
Exact: at most `Rate` units in any window `(now - Period, now]`. A request of cost `c` adds `c` entries.
```
drop entries <= now - Period
count = len(entries)
if count + cost <= Rate: append cost × now; allowed; Remaining = Rate - count - cost
else:                    denied; Remaining = Rate - count
                         k = count + cost - Rate          // entries that must expire first
                         RetryAfter = entries[k-1] + Period - now
ResetAfter = (newest entry + Period - now), or 0 if empty
TTL = max(Period, ResetAfter) (+1 ms), so entries still in the future after a backwards clock step are never evicted early
```
Memory is O(Rate) per key, hence `Rate <= MaxSlidingWindowRate`.

### 4.4 Cost validation (all algorithms)
`cost < 1` or `cost > capacity` (B for TB/GCRA, Rate for sliding log) → `ErrInvalidCost`. Such a request
could never succeed, so it is an input error, not a denial.

## 5. Backends and data model

### 5.1 In-memory (`ratelimit/memory`)
```go
type Options struct {
    Shards        int           // default 64 (<= 0), rounded up to next power of two
    MaxKeys       int           // default 1_000_000 across all shards (0); < 0 = unlimited
    SweepInterval time.Duration // default 1m (0); < 0 disables the background janitor
    Clock         clock.Clock   // default clock.Real()
}
func New(opts Options) *Store         // implements ratelimit.Limiter
func (s *Store) Sweep() int            // removes expired entries now; returns count (tests call this)
func (s *Store) Len() int
```
- Shard chosen by `fnv64a(key) & (Shards-1)`; each shard: `sync.Mutex` + `map[string]*entry`.
- `entry{ algo ratelimit.Algorithm; limitHash uint64; state any; expiresAt int64 }`.
  If the stored `algo`/limit hash differs from the request's (policy changed), the state is reset.
- Expired entries are treated as absent on read and removed by `Sweep`.
- At `MaxKeys`, inserting a new key first sweeps that shard; if still full → `ErrCapacity`.

### 5.2 Redis (`ratelimit/redisstore`)
```go
type Options struct {
    Client    redis.UniversalClient // required; ContextTimeoutEnabled must be true on *redis.Client/*redis.ClusterClient/*redis.Ring
    KeyPrefix string                // default "rld"
    Timeout   time.Duration         // per call, default 50ms
    Clock     clock.Clock           // default clock.Real()
}
func New(opts Options) (*Store, error) // loads scripts (SCRIPT LOAD) eagerly with max(Timeout, 5s)
func (s *Store) Ping(ctx context.Context) error
```
`New` rejects `*redis.Client`, `*redis.ClusterClient`, and `*redis.Ring` instances with `ContextTimeoutEnabled == false` because go-redis otherwise ignores per-call `context.WithTimeout` deadlines on socket reads.

Key layout (one key per limited entity; every key has a TTL via `PEXPIRE`):

| Algorithm | Key | Type | Content |
|---|---|---|---|
| token_bucket | `{prefix}:v1:tb:{lh}:{key}` | HASH | `tokens` (string float), `last` (µs) |
| gcra | `{prefix}:v1:gcra:{lh}:{key}` | STRING | TAT in µs |
| sliding_window_log | `{prefix}:v1:swl:{lh}:{key}` | ZSET | score = timestamp µs, member = `"{now}:{nonce}:{i}"` |

`{lh}` is the first 8 hex chars of an FNV-64a hash of `(Rate, Period_µs, EffectiveBurst())` (so `Burst 0` and `Burst == Rate` share state, exactly as in the memory backend), so changing a policy's limit (`A → B`) starts
fresh state (matching the memory backend; old keys simply expire). If a key alternates back (`A → B → A`) within A's TTL, the two backends differ: the memory store holds one entry per key and overwrote A's state with B (so returning to A starts fresh), whereas Redis keeps separate keys per `{alg}:{lh}` and resumes A's prior state until that key expires. The `key` is the service's `{policy}:{client key}` (see §6). Scripts live in `ratelimit/redisstore/scripts/*.lua`,
are embedded with `//go:embed`, receive `KEYS[1]` plus `ARGV = now_us, rate, period_us, burst, cost[, nonce]`,
and return `{allowed, remaining, retry_after_us, reset_after_us}` as integers. The nonce (8 random bytes, hex) keeps
sliding-log members unique across replicas. Each script touches exactly one key → atomic and Cluster-safe.

### 5.3 Conformance (`ratelimit/ratelimittest`)
```go
type Factory func(t *testing.T, clk *clock.Fake) ratelimit.Limiter
func Run(t *testing.T, newLimiter Factory, opts Options) // AdvanceHook syncs external time (e.g. miniredis.FastForward); SkipTTL skips expired_key_is_fresh
```
A table of scenarios (sequences of `{advance, key, limit, cost} → expected Decision`) shared by both
backends. For Redis, the factory uses miniredis; because `now` comes from the fake clock, results are
deterministic. Miniredis TTLs are advanced with `mr.FastForward` in step with the fake clock.

## 6. Service layer

### 6.1 Configuration (`configs/ratelimitd.example.yaml`)
```yaml
server:
  http_addr: ":8080"
  grpc_addr: ":9090"
  shutdown_timeout: 8s
backend:
  type: redis            # redis | memory
  redis:
    addr: "localhost:6379"
    db: 0
    timeout: 50ms
    key_prefix: "rld"
  memory:
    max_keys: 1000000
on_backend_error: allow  # allow (fail-open) | deny (fail-closed)
log_level: info
policies:
  - name: api-default
    algorithm: gcra
    rate: 100
    period: 1m
    burst: 20
  - name: login
    algorithm: sliding_window_log
    rate: 5
    period: 15m
  - name: uploads
    algorithm: token_bucket
    rate: 10
    period: 1s
    burst: 50
```
Environment overrides (secrets only ever come from env): `RATELIMITD_CONFIG` (path), `RATELIMITD_HTTP_ADDR`,
`RATELIMITD_GRPC_ADDR`, `RATELIMITD_REDIS_ADDR`, `RATELIMITD_REDIS_PASSWORD`, `RATELIMITD_API_TOKEN`.
Policy names match `^[a-z0-9][a-z0-9_-]{0,62}$`, must be unique, and each `Limit` must pass `Validate()`.

### 6.2 `internal/service.Checker`
```go
type CheckRequest  struct { Policy, Key string; Cost int64 } // Cost 0 → 1
type CheckResult   struct { ratelimit.Decision; Degraded bool }
func NewChecker(policies map[string]ratelimit.Limit, l ratelimit.Limiter, failOpen bool, m *metrics.Metrics) *Checker
func (c *Checker) Check(ctx context.Context, r CheckRequest) (CheckResult, error)
```
Store key = `{policy}:{key}` when that is at most 256 bytes, else `{policy}#{sha256hex(key)}` (policy names match `^[a-z0-9][a-z0-9_-]{0,62}$`, so the forms cannot collide; client keys up to 256 bytes are accepted, NFR-05). Errors: `ErrUnknownPolicy`; `ratelimit.ErrInvalid*` pass through.
On `ErrBackend`/`ErrCapacity`/context deadline: fail-open → `Allowed: true, Degraded: true, Remaining: -1`
(the one place `Remaining` is -1, meaning unknown); fail-closed → `ErrUnavailable`.
Errors caused by a caller-cancelled or already-expired context are not counted as backend errors or degraded decisions; limiter timeouts with a live caller context are.

## 7. API contracts

### 7.1 HTTP
`POST /v1/check` — `Content-Type: application/json`, body ≤ 4 KiB, unknown fields rejected.
```json
{ "policy": "api-default", "key": "user:42", "cost": 1 }
```
`200 OK` for any decision (allowed or not; the caller enforces):
```json
{ "allowed": false, "limit": 20, "remaining": 0, "retry_after_ms": 600, "reset_after_ms": 12000, "degraded": false }
```
Headers on every 200: `RateLimit-Limit`, `RateLimit-Remaining`, `RateLimit-Reset` (seconds, ceil); plus
`Retry-After` (seconds, ceil) when denied. Millisecond fields in the body are `ceil(µs/1000)`.

| Status | When | Body |
|---|---|---|
| 400 | malformed JSON, unknown field, empty/oversized key, invalid cost | `{"error":{"code":"invalid_argument","message":"..."}}` |
| 401 | token configured and missing/wrong | `code: unauthenticated` |
| 404 | unknown policy | `code: not_found` |
| 405 / 415 / 413 | wrong method / content type / body too large | matching code |
| 503 | backend failure with `on_backend_error: deny` | `code: unavailable` |

`GET /healthz` → `200 ok` always while the process is serving. `GET /readyz` → `200` if the backend pings
within 200 ms, else `503`. `GET /metrics` → Prometheus text format.
Server timeouts: read header 5 s, read 10 s, write 10 s, idle 60 s.

### 7.2 gRPC — `api/proto/ratelimitd/v1/ratelimit.proto`
```proto
syntax = "proto3";
package ratelimitd.v1;
option go_package = "github.com/nadarallen/ratelimitd/gen/ratelimitd/v1;ratelimitdv1";
import "google/protobuf/duration.proto";

service RateLimitService {
  rpc Check(CheckRequest) returns (CheckResponse);
}
message CheckRequest  { string policy = 1; string key = 2; int64 cost = 3; }
message CheckResponse {
  bool allowed = 1; int64 limit = 2; int64 remaining = 3;
  google.protobuf.Duration retry_after = 4; google.protobuf.Duration reset_after = 5;
  bool degraded = 6;
}
```
Status codes: `InvalidArgument`, `NotFound` (policy), `Unauthenticated`, `Unavailable` (fail-closed),
`DeadlineExceeded` (raised by the caller's own gRPC deadline; a backend timeout follows `on_backend_error`). One exception to HTTP parity: a `key` (or `policy`) that is not valid UTF-8 is rejected by the
protobuf runtime before the handler runs, so the client gets `Internal` (not `InvalidArgument`) and nothing reaches
the store. Auth: metadata `authorization: Bearer <token>`. Also registers `grpc.health.v1.Health`
(serving status follows `/readyz`) and server reflection.
Fixed server limits: received message 4 KiB, header list 1 MiB, 250 concurrent streams per connection, idle
connections closed after 5 min, client keepalive pings no more often than every 10 s (allowed without streams).

### 7.3 Envoy external rate limit (stretch, ST-01)
Implements `envoy.service.ratelimit.v3.RateLimitService/ShouldRateLimit` on the same gRPC server.
Config maps `domain` + descriptor entries to a policy:
```yaml
envoy:
  domains:
    - domain: edge
      descriptors:
        - key: remote_address   # descriptor entry key
          policy: api-default   # client key = entry value
```
Each descriptor in the request is checked; overall code is `OVER_LIMIT` if any is denied. Response carries
per-descriptor `DescriptorStatus` and `RateLimit-*` headers via `response_headers_to_add`. Unmatched
descriptors → `OK` (Envoy's own convention). `hits_addend` maps to cost.

### 7.4 NGINX (stretch, ST-02)
`GET /v1/authz?policy=..` with key from header `X-RateLimit-Key` (set by NGINX, e.g. `$binary_remote_addr`).
Because `auth_request` only understands 2xx/401/403, it returns `204` when allowed and `403` when denied;
the example `nginx.conf` maps `error_page 403 = @ratelimited` → `429`.

## 8. Metrics (`internal/metrics`)
| Name | Type | Labels |
|---|---|---|
| `ratelimitd_decisions_total` | counter | `policy`, `algorithm`, `result` = allowed/denied/degraded |
| `ratelimitd_backend_duration_seconds` | histogram (buckets 50 µs–100 ms) | `backend`, `algorithm` |
| `ratelimitd_backend_errors_total` | counter | `backend`, `kind` = timeout/error/capacity |
| `ratelimitd_request_duration_seconds` | histogram | `transport` = http/grpc, `code` |
| `ratelimitd_memory_keys` | gauge | — |

Never label by key (unbounded cardinality). Policy names are bounded by config.

## 9. Error handling
- Library: sentinel errors (§3), wrapped with `fmt.Errorf("%w: ...")`; callers use `errors.Is`.
- Redis errors, timeouts and `NOSCRIPT` after the fallback all become `ErrBackend` (wrapping the cause).
  Each call uses `context.WithTimeout(ctx, opts.Timeout)`.
- Service maps errors to HTTP/gRPC codes in exactly one function per transport (`toHTTP`, `toStatus`).
- Panics in handlers are recovered by middleware/interceptor → 500/`Internal`, logged at `error`. HTTP logs the
  stack; the gRPC unary interceptor logs only the method name. Neither logs the request or the panic value.
- Shutdown order: health goes `NOT_SERVING` (`health.Server.Shutdown`), both transports drain within
  `shutdown_timeout`, and streaming RPCs (health `Watch`, reflection) are ended after 100 ms. A stream client
  that stops reading can still hold shutdown until the force-stop at `shutdown_timeout`, which then returns an error.
  Work still running at the timeout is force-stopped, logged and returned as an error. The backend is closed only
  after all handlers return (waited for up to 500 ms more; otherwise it is left to process exit).
- Keep `shutdown_timeout` below the container's stop grace period (`docker stop` and Compose default to 10 s; the
  default `shutdown_timeout` is 8 s), leaving at least a second of margin, or SIGKILL can arrive first.
- Readiness follows the backend ping even under `on_backend_error: allow`: a Redis outage turns `/readyz` to 503 and
  gRPC health to `NOT_SERVING` on every replica, so a health-gated load balancer stops sending traffic and fail-open
  never takes effect for callers behind it. Gate on `/healthz` (liveness) if fail-open must hold.
- Startup fails fast on invalid config or (in `redis` mode) if scripts cannot be loaded.

## 10. Security model
- **Deployment assumption:** an internal service on a private network, called by other services, not
  by browsers. TLS is terminated by the platform (mesh/ingress); the server can serve plain HTTP/gRPC.
- **Authentication:** optional shared bearer token (`RATELIMITD_API_TOKEN`), compared with
  `crypto/subtle.ConstantTimeCompare`. When unset, the server logs a warning at startup.
- **Abuse resistance:** clients cannot define limits (server-side policies); key ≤ 256 bytes; body ≤ 4 KiB;
  cost bounded by capacity; memory key cap; Redis TTLs on every key; HTTP server timeouts against slowloris.
- **Redis:** password from env only; Lua scripts take data only via `KEYS`/`ARGV` (no string-built
  scripts → no script injection); key prefix isolates tenants sharing a Redis.
- **Privacy:** keys may hold user IDs/IPs → never logged at `info`, never used as metric labels.
- **Supply chain:** minimal deps, `go.sum` committed, gitleaks in CI, distroless non-root image.
- **Known limits:** fail-open means a Redis outage disables limiting (by design, configurable); a
  compromised client holding the token can exhaust other clients' keys inside a shared policy.

## 11. Directory layout to build
```
.
├── cmd/ratelimitd/main.go
├── clock/                      clock.go, fake.go, clock_test.go
├── ratelimit/                  limit.go, decision.go, errors.go, limiter.go, limit_test.go, doc.go, example_test.go
│   ├── algo/                   tokenbucket.go, gcra.go, slidinglog.go, *_test.go, fuzz_test.go
│   ├── memory/                 store.go, shard.go, store_test.go, bench_test.go
│   ├── redisstore/             store.go, scripts.go, scripts/{tokenbucket,gcra,slidinglog}.lua,
│   │                           store_test.go (miniredis), integration_test.go (//go:build integration), bench_test.go
│   └── ratelimittest/          conformance.go, scenarios.go
├── internal/
│   ├── config/                 config.go, config_test.go, testdata/*.yaml
│   ├── service/                checker.go, checker_test.go
│   ├── metrics/                metrics.go, metrics_test.go
│   ├── auth/                   auth.go, auth_test.go
│   ├── httpapi/                handler.go, middleware.go, errors.go, handler_test.go
│   ├── grpcapi/                server.go, errors.go, server_test.go (bufconn)
│   └── server/                 server.go, server_test.go
├── api/proto/ratelimitd/v1/ratelimit.proto
├── gen/ratelimitd/v1/          generated, committed
├── configs/ratelimitd.example.yaml
├── deploy/prometheus.yml
├── loadtest/k6/                http.js, grpc.js, distributed.js; loadtest/results/.gitkeep
├── docs/                       ARCHITECTURE.md, REQUIREMENTS.md, decisions/, plans/, images/
├── .github/workflows/          ci.yml, release.yml
├── Dockerfile  docker-compose.yml  Makefile  buf.yaml  buf.gen.yaml  .golangci.yml  .env.example
└── README.md  LICENSE  AGENTS.md
```

## 12. Testing strategy
| Layer | Technique | Where |
|---|---|---|
| Algorithms | Table-driven tests over request schedules with exact expected decisions; Go fuzzing of invariants (`0 <= Remaining <= capacity`, never more than capacity allowed within any window). | `ratelimit/algo` |
| Equivalence | GCRA ≡ token bucket property test over random schedules (fixed seed). | `ratelimit/algo` |
| Backends | One conformance suite run against memory (fake clock) and Redis (miniredis + fake clock). | `ratelimittest`, both stores |
| Concurrency | 200 goroutines × 1 request on one key → exactly `B` allowed; run with `-race`. | memory, redisstore |
| Integration | testcontainers Redis 8.2: conformance suite, real `EVALSHA`/`NOSCRIPT` recovery, two `Store`s on one Redis never jointly exceed the limit, TTLs set. | `//go:build integration` |
| Service | `Checker` with a stub `Limiter` that returns errors → fail-open/closed behaviour. | `internal/service` |
| Transports | `httptest` for HTTP; `bufconn` for gRPC; golden JSON for responses. | `internal/httpapi`, `internal/grpcapi` |
| End-to-end | `internal/server` test starts the full server on random ports with the memory backend. | `internal/server` |
| Load | k6 against docker-compose; thresholds on p99 latency and on distributed correctness. | `loadtest/k6` |
| Benchmarks | `go test -bench` per algorithm × backend, `-benchmem`. | `bench_test.go` files |

Fake clock: unit tests never sleep. Redis TTL behaviour in miniredis is driven with `FastForward`.
