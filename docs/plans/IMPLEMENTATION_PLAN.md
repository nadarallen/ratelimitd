# Implementation plan — ratelimitd

Read `docs/ARCHITECTURE.md` first: it defines the types, formulas, key layout and API contracts this plan
refers to (§ numbers below point into it). Requirement IDs come from `docs/REQUIREMENTS.md`.

**Rules for every task:** implement the named tests with the stated assertions (more tests are welcome),
run the acceptance command, then tick the box in the same commit. Unit tests never sleep; they advance
`clock.Fake`. A milestone is done when all its boxes are ticked and `make check` passes (from M0.2 on).

## Milestone overview

| Milestone | Content | Est. hours |
|---|---|---|
| M0 | Repo scaffold, tooling, clock | 3 |
| M1 | Core types, three algorithms, memory backend, conformance suite | 11 |
| M2 | Redis backend (Lua), miniredis + testcontainers tests | 8 |
| M3 | Config, service core, HTTP API, server wiring | 7 |
| M4 | gRPC API | 4 |
| M5 | Metrics, logging, auth, fail mode | 4 |
| M6 | Docker, docker-compose, k6 load tests | 4 |
| M7 | CI (GitHub Actions) + container release | 3 |
| M8 | Benchmarks, demo & README screenshots | 4 |
| **MVP total** | | **48 h** (≈ 2.5–3 weeks at 16–20 h/week) |
| S1–S6 | Stretch goals (Envoy, NGINX, Redis clock, admin, deploy, extras) | 22 |

---

## M0 — Scaffold (3 h)

### - [x] M0.1 Module and tooling
**Files:** `go.mod`, `Makefile`, `.golangci.yml`, `.env.example`, `loadtest/results/.gitkeep`, `docs/images/.gitkeep`
**Behaviour:**
- `go mod init github.com/nadarallen/ratelimitd`; `go` directive = current stable Go.
- Makefile targets: `test` (`go test -race ./...`), `test-integration` (`go test -race -tags integration ./...`),
  `lint` (`golangci-lint run`), `proto` (`buf generate`), `cover` (writes `coverage.out`, prints total),
  `bench`, `check` (= `vet` + `lint` + `test`), `run`, `docker`.
- `.golangci.yml`: enable `govet`, `staticcheck`, `errcheck`, `ineffassign`, `unused`, `gosec`, `revive`, `misspell`, `errorlint`.
- `.env.example`: `RATELIMITD_REDIS_PASSWORD=`, `RATELIMITD_API_TOKEN=` (empty placeholders).
**Tests:** none (tooling).
**Edge cases:** `make check` must pass on an empty module (no packages yet → vet/test are no-ops).
**Acceptance:** `go mod tidy && make check`
**Done when:** the command passes and no generated/output files are tracked.

### - [x] M0.2 Clock package
**Files:** `clock/clock.go`, `clock/fake.go`, `clock/clock_test.go`
**Signatures:**
```go
type Clock interface { Now() time.Time }
func Real() Clock
type Fake struct { /* mu sync.Mutex; t time.Time */ }
func NewFake(t time.Time) *Fake
func (f *Fake) Now() time.Time
func (f *Fake) Advance(d time.Duration)   // panics if d < 0
func (f *Fake) Set(t time.Time)
```
**Tests:**
- `TestFakeStartsAtGivenTime` — `NewFake(t0).Now()` equals `t0`.
- `TestFakeAdvance` — table: advances of 0, 1µs, 1h accumulate exactly.
- `TestFakeAdvanceNegativePanics` — `Advance(-1)` panics.
- `TestFakeConcurrentAccess` — 100 goroutines call `Advance(1µs)`/`Now` under `-race`; final time = t0 + 100µs.
- `TestRealIsMonotonicEnough` — two `Real().Now()` calls are non-decreasing.
**Edge cases:** zero duration; concurrent use.
**Acceptance:** `go test -race ./clock/...`
**Done when:** tests pass; package has a doc comment.

---

## M1 — Core library (11 h)

### - [x] M1.1 Public types and validation (FR-01, FR-05)
**Files:** `ratelimit/doc.go`, `ratelimit/limit.go`, `ratelimit/decision.go`, `ratelimit/errors.go`, `ratelimit/limiter.go`, `ratelimit/limit_test.go`
**Signatures:** exactly as ARCHITECTURE §3, plus
```go
func ValidateKey(key string) error          // ErrInvalidKey if empty or len > MaxKeyLen
func (l Limit) ValidateCost(cost int64) error // ErrInvalidCost if cost < 1 or > capacity (§4.4)
func (l Limit) Capacity() int64              // EffectiveBurst for TB/GCRA, Rate for sliding log
func (l Limit) EmissionInterval() int64      // T in µs = ceil(Period.Microseconds()/Rate), min 1
func ParseAlgorithm(s string) (Algorithm, error)
```
**Tests:**
- `TestLimitValidate` — table: valid TB/GCRA/SWL pass; `Rate<=0`, `Period<1ms`, `Burst<0`, unknown algorithm,
  GCRA with `Rate > Period_µs`, SWL with `Burst != 0 && Burst != Rate`, SWL with `Rate > 10000` → each returns an error that `errors.Is(err, ErrInvalidLimit)`.
- `TestEffectiveBurst` — `Burst 0 → Rate`; `Burst 5 → 5`.
- `TestCapacity` — TB/GCRA use burst, SWL uses rate.
- `TestEmissionInterval` — `100/1m → 600000µs`; `3/1s → 333334µs`; `1000/1ms → 1` (minimum).
- `TestValidateCost` — 0, -1, capacity+1 fail with `ErrInvalidCost`; 1 and capacity pass.
- `TestValidateKey` — "", 257-byte key fail; 1-byte and 256-byte keys pass.
- `TestParseAlgorithm` — the three names round-trip; "fixed_window" errors.
**Edge cases:** integer overflow and float precision loss are impossible within validated ranges (document max `Period` = 365 days and `EffectiveBurst * T <= 2^52 µs`).
**Acceptance:** `go test -race ./ratelimit/`
**Done when:** tests pass; every exported name has a doc comment.

### - [x] M1.2 Token bucket algorithm (FR-02)
**Files:** `ratelimit/algo/tokenbucket.go`, `ratelimit/algo/tokenbucket_test.go`, `ratelimit/algo/doc.go`
**Signatures:**
```go
type TokenBucketState struct { Tokens float64; Last int64 } // Last in µs
// TokenBucket applies one request. state == nil means "no state yet".
// Returns the new state (always non-nil), the decision, and the TTL in µs for persisting the state.
func TokenBucket(state *TokenBucketState, nowUs int64, l ratelimit.Limit, cost int64) (TokenBucketState, ratelimit.Decision, int64)
```
**Behaviour:** formulas in ARCHITECTURE §4.1. Write the arithmetic in the exact order given there and keep it
identical in the Lua port (M2.2) so float results match bit-for-bit. Assumes the limit and cost are already validated.
**Tests:**
- `TestTokenBucketFreshKeyAllowsBurst` — burst 5: five cost-1 requests at the same instant allowed with Remaining 4,3,2,1,0; sixth denied.
- `TestTokenBucketRetryAfter` — rate 10/s, burst 1: after one request, the next at the same instant is denied with `RetryAfter == 100ms`.
- `TestTokenBucketRefill` — table of (advance, expected Allowed, Remaining) rows, including partial refill (50 ms → 0.5 token → denied, Remaining 0) and full refill capped at burst.
- `TestTokenBucketCostGreaterThanOne` — cost 3 with 2 tokens denied, `RetryAfter` = time for 1 token; state tokens unchanged except refill.
- `TestTokenBucketDeniedDoesNotConsume` — a denied request leaves `Tokens` equal to the refilled value.
- `TestTokenBucketClockGoesBackwards` — `now < Last` → elapsed treated as 0, no panic, no token gain.
- `TestTokenBucketResetAfterAndTTL` — after draining burst 10 at 10/s, `ResetAfter == 1s` and TTL ≥ ResetAfter.
**Edge cases:** clock skew backwards; very long idle (tokens capped); cost == burst.
**Acceptance:** `go test -race ./ratelimit/algo/ -run TokenBucket`
**Done when:** tests pass.

### - [x] M1.3 GCRA algorithm (FR-03)
**Files:** `ratelimit/algo/gcra.go`, `ratelimit/algo/gcra_test.go`
**Signatures:**
```go
type GCRAState struct { TAT int64 } // µs
func GCRA(state *GCRAState, nowUs int64, l ratelimit.Limit, cost int64) (GCRAState, ratelimit.Decision, int64)
```
**Behaviour:** ARCHITECTURE §4.2. On deny the returned state equals the input (or `{TAT: now}` if nil).
**Tests:**
- `TestGCRAFreshKeyAllowsBurst` — rate 10/s burst 5: 5 allowed (Remaining 4..0), 6th denied with `RetryAfter == 100ms`.
- `TestGCRASteadyRate` — after the burst, one request every `T` is always allowed; one every `T-1µs` eventually denied.
- `TestGCRARetryAfterIsExact` — advancing by exactly the returned `RetryAfter` makes the same request succeed; by `RetryAfter-1µs` it fails.
- `TestGCRACost` — cost 3 consumes 3·T; remaining drops by 3.
- `TestGCRAResetAfter` — drained bucket: `ResetAfter == B·T`.
- `TestGCRAClockGoesBackwards` — `now < TAT - burstOffset` handled without negative Remaining.
- `TestGCRAEquivalentToTokenBucket` — fixed seed (`rand.New(rand.NewPCG(1,2))`), 1 000 random (advance, cost) steps, `Period` divisible by `Rate`: `Allowed` and `Remaining` identical at every step.
**Edge cases:** `T` rounding (rate not dividing period); cost == burst.
**Acceptance:** `go test -race ./ratelimit/algo/ -run GCRA`
**Done when:** tests pass, including the equivalence property.

### - [x] M1.4 Sliding-window log algorithm (FR-04)
**Files:** `ratelimit/algo/slidinglog.go`, `ratelimit/algo/slidinglog_test.go`
**Signatures:**
```go
type SlidingLogState struct { Entries []int64 } // sorted ascending, µs
func SlidingLog(state *SlidingLogState, nowUs int64, l ratelimit.Limit, cost int64) (SlidingLogState, ratelimit.Decision, int64)
```
**Behaviour:** ARCHITECTURE §4.3. Prune with a binary search (`sort.Search`), not a linear scan. Do not alias
the input slice in a way that corrupts it on deny.
**Tests:**
- `TestSlidingLogAllowsRateInWindow` — rate 3/1s: 3 allowed at t=0, 4th denied with `RetryAfter == 1s`.
- `TestSlidingLogBoundaryIsExclusive` — entry at t=0 expires at exactly t=Period (window is `(now-Period, now]`).
- `TestSlidingLogNoBoundaryBurst` — the classic fixed-window flaw: 3 at t=0.9s, then at t=1.1s still denied (contrast documented in a comment).
- `TestSlidingLogRetryAfterWithCost` — entries at 0,100,200 ms, rate 3, cost 2 at 500 ms → `RetryAfter` = 100 ms + 1s − 500 ms = 600 ms.
- `TestSlidingLogResetAfter` — equals newest + Period − now; 0 for an empty log.
- `TestSlidingLogDenyDoesNotMutate` — on deny, the returned entries equal the pruned input; no new entries.
**Edge cases:** empty state; all entries expired; cost == rate.
**Acceptance:** `go test -race ./ratelimit/algo/ -run SlidingLog`
**Done when:** tests pass.

### - [x] M1.5 Algorithm fuzz tests (NFR-01)
**Files:** `ratelimit/algo/fuzz_test.go`
**Tests:**
- `FuzzTokenBucketInvariants` — inputs (rate, burst, periodMs, a byte slice decoded into (advance, cost) steps): `0 <= Remaining <= capacity`; `RetryAfter == 0` iff allowed; total allowed cost in any `Period` ≤ burst + rate.
- `FuzzGCRAInvariants` — same invariants.
- `FuzzSlidingLogInvariants` — allowed cost in any window of length `Period` ≤ rate (check by replaying the allowed list).
**Edge cases:** the fuzzer must clamp inputs into valid ranges (`Validate()` passes) rather than skip them.
**Acceptance:** `go test ./ratelimit/algo/ -run '^$' -fuzz FuzzTokenBucketInvariants -fuzztime 20s` (repeat per fuzz target); seed corpus runs in plain `go test`.
**Done when:** 20 s of fuzzing per target finds nothing; any found crashers are committed under `testdata/fuzz/`.

### - [x] M1.6 Conformance suite (FR-08)
**Files:** `ratelimit/ratelimittest/conformance.go`, `ratelimit/ratelimittest/scenarios.go`
**Signatures:**
```go
type Factory func(t *testing.T, clk *clock.Fake) ratelimit.Limiter
// AdvanceHook lets a backend keep external time in sync (e.g. miniredis FastForward). May be nil.
// SkipTTL skips expired_key_is_fresh when external TTL clocks cannot be fast-forwarded.
type Options struct { AdvanceHook func(d time.Duration); SkipTTL bool }
func Run(t *testing.T, newLimiter Factory, opts Options)
```
**Behaviour:** each scenario creates a fresh limiter and replays steps `{Advance, Key, Limit, Cost, Want Decision or WantErr}`.
Scenarios (sub-test names): `token_bucket/burst_then_deny`, `token_bucket/refill`, `gcra/burst_then_deny`, `gcra/steady_rate`,
`sliding_window_log/window_expiry`, `sliding_window_log/cost`, `keys_are_isolated`, `invalid_cost`, `invalid_key`,
`policy_change_resets_state` (same key, different Limit → treated as fresh), `expired_key_is_fresh` (advance > TTL).
Expected decisions are exact (all durations in µs).
**Tests:** this package is a test helper; it is exercised by M1.7 and M2.3.
**Edge cases:** scenarios must not depend on map iteration order or wall time.
**Acceptance:** `go vet ./ratelimit/ratelimittest/`
**Done when:** compiles; used by M1.7.

### - [x] M1.7 In-memory backend (FR-06, NFR-01, NFR-05)
**Files:** `ratelimit/memory/store.go`, `ratelimit/memory/shard.go`, `ratelimit/memory/store_test.go`
**Signatures:** ARCHITECTURE §5.1.
**Behaviour:** validate key/limit/cost → pick shard → lock → load entry (absent if expired or algo/limit hash differ)
→ call the `algo` function → store state with `expiresAt = now + ttl` → unlock. Janitor goroutine runs `Sweep` every
`SweepInterval` using a real ticker and stops on `Close()`. `Close` is idempotent; `Allow` after `Close` returns an error.
**Tests:**
- `TestMemoryConformance` — `ratelimittest.Run` with a fake clock.
- `TestMemoryConcurrentSingleKey` — 200 goroutines × 1 request, burst 50 → exactly 50 allowed (run with `-race`).
- `TestMemoryConcurrentManyKeys` — 64 keys × 50 goroutines; per-key allowed == burst.
- `TestMemorySweepRemovesExpired` — 10 keys, advance past TTL, `Sweep() == 10`, `Len() == 0`.
- `TestMemoryMaxKeys` — `MaxKeys 2`: third new key → `ErrCapacity`; after expiry + new key → success (sweep on insert).
- `TestMemoryCloseIsIdempotent` — `Close()` twice returns nil; `Allow` after close returns an error.
**Edge cases:** `Shards` not a power of two → rounded up; zero `MaxKeys`/`SweepInterval` → defaults (`1_000_000` / `1m`); negative `MaxKeys` = unlimited; negative `SweepInterval` = janitor disabled.
**Acceptance:** `go test -race ./ratelimit/...`
**Done when:** tests pass; coverage of `ratelimit/...` ≥ 80 % (`make cover`).

### - [x] M1.8 Library example
**Files:** `ratelimit/example_test.go`
**Tests:** `ExampleLimiter` — memory store with a fake clock, GCRA 2/s burst 2, three calls; `// Output:` shows `true true false`.
**Acceptance:** `go test ./ratelimit/ -run Example`
**Done when:** the example renders on pkg.go.dev-style docs (`go doc`).

---

## M2 — Redis backend (8 h)

### - [x] M2.1 Store skeleton and script loading (FR-07)
**Files:** `ratelimit/redisstore/store.go`, `ratelimit/redisstore/scripts.go`, `ratelimit/redisstore/scripts/*.lua` (stubs), `ratelimit/redisstore/store_test.go`
**Signatures:** ARCHITECTURE §5.2. `scripts.go` embeds `scripts/*.lua` via `//go:embed` and builds `*redis.Script` values.
**Behaviour:** `New` validates options (nil client or missing `ContextTimeoutEnabled` → error), applies defaults, runs `SCRIPT LOAD` for all scripts; `Allow`
validates input, builds key `"{prefix}:v1:{tb|gcra|swl}:{lh}:{key}"`, calls `script.Run` (EVALSHA, EVAL fallback) with a
per-call timeout, maps any Redis/network/timeout error to `ErrBackend` (wrapped). `Close` does **not** close the
caller's client.
**Tests (miniredis):**
- `TestNewRequiresClient` — nil client → error.
- `TestNewLoadsScripts` — after `New`, `SCRIPT EXISTS` for each SHA returns 1.
- `TestKeyLayout` — table: algorithm → expected Redis key string.
- `TestBackendErrorIsWrapped` — closed miniredis → `errors.Is(err, ratelimit.ErrBackend)`.
- `TestTimeout` — a client pointed at a listener that never answers; `Timeout 20ms` → `ErrBackend` within 200 ms.
**Acceptance:** `go test -race ./ratelimit/redisstore/ -run 'TestNew|TestKey|TestBackend|TestTimeout'`
**Done when:** tests pass.

### - [x] M2.2 Lua scripts for the three algorithms (FR-02..04, FR-07)
**Files:** `ratelimit/redisstore/scripts/tokenbucket.lua`, `gcra.lua`, `slidinglog.lua`
**Behaviour:** ports of ARCHITECTURE §4.1–4.3 with the argument contract in §5.2; return `{allowed, remaining,
retry_after_us, reset_after_us}` as integers (Lua floors with `math.floor`, ceil with `math.ceil`). Every write sets
`PEXPIRE` (ms, `ceil(ttl_us/1000)+1`). Token-bucket tokens are stored with `string.format('%.17g', tokens)` so they
round-trip exactly. Sliding log uses `ZREMRANGEBYSCORE key -inf (now-period)` inclusive of the boundary as specified,
`ZCARD`, `ZRANGE key k-1 k-1 WITHSCORES` for the retry calculation, and `ZADD` of `cost` members `now:nonce:i`.
**Tests:** covered by M2.3 (scripts are only testable through the store).
**Edge cases:** missing key; key of the wrong type (left by a different algorithm) cannot happen because the algorithm is in the key.
**Acceptance:** `go test -race ./ratelimit/redisstore/`
**Done when:** M2.3 passes.

### - [x] M2.3 Redis conformance and concurrency (FR-08, NFR-01)
**Files:** `ratelimit/redisstore/store_test.go` (extend)
**Tests (miniredis):**
- `TestRedisConformance` — `ratelimittest.Run` with a fake clock; `AdvanceHook` calls `mr.FastForward(d)`.
- `TestRedisMatchesMemory` — same 500-step random schedule (fixed seed) against both stores, for each algorithm: decisions identical.
- `TestRedisConcurrentSingleKey` — 200 goroutines, burst 50 → exactly 50 allowed.
- `TestRedisKeysHaveTTL` — after a request, `mr.TTL(key) > 0` for each algorithm.
- `TestRedisSlidingLogMembersUnique` — two stores (different nonces) at the same `now` add distinct members (ZCARD == 2).
**Edge cases:** policy change on the same key: the limit hash `{lh}` in the Redis key (ARCHITECTURE §5.2) gives fresh state, so `policy_change_resets_state` passes for Redis too.
**Acceptance:** `go test -race ./ratelimit/redisstore/`
**Done when:** tests pass; memory and Redis are proven equivalent.

### - [x] M2.4 Integration tests against real Redis (NFR-02)
**Files:** `ratelimit/redisstore/integration_test.go` (`//go:build integration`)
**Tests (testcontainers, `redis:8.2-alpine`):**
- `TestIntegrationConformance` — conformance suite against real Redis (real clock not needed: fake clock still supplies `now`; TTL-dependent scenarios use short periods and `Skip` the TTL scenario).
- `TestIntegrationNoScriptRecovery` — `SCRIPT FLUSH`, then `Allow` still succeeds (EVAL fallback).
- `TestIntegrationTwoStoresShareLimit` — two `Store`s with separate clients, 100 goroutines each on one key, burst 30 → total allowed == 30.
- `TestIntegrationRedisDown` — stop the container; `Allow` returns `ErrBackend` within `Timeout + 100ms`.
**Acceptance:** `go test -race -tags integration ./ratelimit/redisstore/` (needs Docker)
**Done when:** passes locally and in CI (M7).

---

## M3 — Config, service and HTTP (7 h)

### - [x] M3.1 Config loading (FR-09)
**Files:** `internal/config/config.go`, `internal/config/config_test.go`, `internal/config/testdata/{valid,dup_policy,bad_algo,bad_name}.yaml`, `configs/ratelimitd.example.yaml`
**Signatures:**
```go
type Config struct { Server ServerConfig; Backend BackendConfig; OnBackendError string; LogLevel string; Policies []PolicyConfig }
func Load(path string, getenv func(string) string) (*Config, error)
func (c *Config) Validate() error
func (c *Config) Limits() (map[string]ratelimit.Limit, error)
```
**Behaviour:** YAML per ARCHITECTURE §6.1 with `KnownFields(true)`; durations parsed with `time.ParseDuration`; defaults
applied; env overrides from `getenv` (injected for tests).
**Tests:**
- `TestLoadExampleConfig` — `configs/ratelimitd.example.yaml` loads and validates; 3 policies.
- `TestLoadDefaults` — minimal file → http `:8080`, grpc `:9090`, timeout 50 ms, `on_backend_error allow`.
- `TestEnvOverrides` — fake getenv sets addr, Redis addr/password, token; values applied.
- `TestValidateErrors` — table over the testdata files: duplicate policy, unknown algorithm, invalid name, unknown YAML field, invalid limit, bad `on_backend_error`, zero policies → each returns a descriptive error.
- `TestPasswordNotInYAML` — a `password:` field in YAML is rejected (secrets only via env).
**Acceptance:** `go test -race ./internal/config/`
**Done when:** tests pass.

### - [x] M3.2 Service checker (FR-09, FR-14 core)
**Files:** `internal/service/checker.go`, `internal/service/checker_test.go`
**Signatures:** ARCHITECTURE §6.2 (metrics param may be nil until M5).
**Tests:**
- `TestCheckUnknownPolicy` — `errors.Is(err, ErrUnknownPolicy)`.
- `TestCheckDefaultsCostToOne` — stub limiter records cost 1 when request cost is 0.
- `TestCheckNamespacesKey` — stub receives `"api-default:user:42"`.
- `TestCheckFailOpen` — stub returns `ErrBackend` → `Allowed true, Degraded true, Remaining -1`, nil error.
- `TestCheckFailClosed` — same with fail-closed → `errors.Is(err, ErrUnavailable)`.
- `TestCheckInvalidCostPassesThrough` — `ErrInvalidCost` is returned, not treated as a backend failure.
**Acceptance:** `go test -race ./internal/service/`
**Done when:** tests pass.

### - [x] M3.3 HTTP API (FR-10, FR-12, NFR-05)
**Files:** `internal/httpapi/handler.go`, `internal/httpapi/middleware.go`, `internal/httpapi/errors.go`, `internal/httpapi/handler_test.go`, `internal/httpapi/testdata/*.golden.json`
**Signatures:**
```go
type ReadyFunc func(ctx context.Context) error
func NewHandler(c *service.Checker, ready ReadyFunc, opts Options) http.Handler // Options{Token string; Metrics http.Handler; Logger *slog.Logger}
```
**Behaviour:** routes `POST /v1/check`, `GET /healthz`, `GET /readyz`, `GET /metrics` (if provided). Contract and status
table in ARCHITECTURE §7.1. `http.MaxBytesReader` 4 KiB, `DisallowUnknownFields`, recover middleware.
**Tests (httptest):**
- `TestCheckAllowed` — 200, body matches golden, `RateLimit-Limit/Remaining/Reset` headers set, no `Retry-After`.
- `TestCheckDenied` — 200, `allowed:false`, `Retry-After` = ceil seconds.
- `TestCheckErrors` — table: bad JSON, unknown field, empty key, cost -1, cost above capacity, unknown policy, GET method, wrong content type, 5 KiB body, fail-closed backend → expected status and `error.code`.
- `TestHealthz` / `TestReadyz` — readyz 503 when `ReadyFunc` errors.
- `TestPanicRecovered` — a panicking checker stub → 500 JSON, server keeps serving.
**Acceptance:** `go test -race ./internal/httpapi/`
**Done when:** tests pass.

### - [x] M3.4 Server wiring and main (NFR-11)
**Files:** `internal/server/server.go`, `internal/server/server_test.go`, `cmd/ratelimitd/main.go`
**Signatures:**
```go
func New(cfg *config.Config, logger *slog.Logger) (*Server, error) // builds backend, checker, handlers
func (s *Server) Run(ctx context.Context) error                       // blocks until ctx done, then graceful shutdown
func (s *Server) HTTPAddr() string                                     // actual bound address (for :0 in tests)
```
`main`: flag `-config` (default from `RATELIMITD_CONFIG`, else `configs/ratelimitd.example.yaml`), `signal.NotifyContext` for SIGINT/SIGTERM, exit code 1 on error.
**Tests:**
- `TestServerEndToEndMemory` — memory backend, `:0` ports; POST /v1/check 3× on burst-2 policy → allowed, allowed, denied.
- `TestServerGracefulShutdown` — cancel ctx while a slow request is in flight; it completes; `Run` returns nil within `shutdown_timeout`.
- `TestServerRedisUnavailableAtStartup` — Redis backend pointed at a closed port → `New` returns an error (fail fast).
**Acceptance:** `go test -race ./internal/server/ && go build ./cmd/ratelimitd`
**Done when:** tests pass and `go run ./cmd/ratelimitd` (memory config) answers `curl -XPOST localhost:8080/v1/check`.

---

## M4 — gRPC API (4 h)

### - [x] M4.1 Proto and code generation (FR-11)
**Files:** `api/proto/ratelimitd/v1/ratelimit.proto`, `buf.yaml`, `buf.gen.yaml`, `gen/ratelimitd/v1/*.pb.go`
**Behaviour:** proto exactly as ARCHITECTURE §7.2. `buf.gen.yaml` uses local plugins `protoc-gen-go` and
`protoc-gen-go-grpc` (installed with `go install`, versions pinned in the Makefile), `paths=source_relative`, out `gen`.
**Tests:** none (generated code); `buf lint` is the check.
**Acceptance:** `buf lint && make proto && go build ./gen/... && git diff --exit-code gen/`
**Done when:** generated code is committed and regenerating produces no diff.

### - [x] M4.2 gRPC server (FR-11)
**Files:** `internal/grpcapi/server.go`, `internal/grpcapi/errors.go`, `internal/grpcapi/server_test.go`; wire into `internal/server`
**Signatures:**
```go
func Register(s *grpc.Server, c *service.Checker)
func toStatus(err error) error
```
Health service (`grpc/health`) and reflection registered in `internal/server`; health status set from the backend ping.
**Tests (bufconn):**
- `TestGRPCCheckAllowedAndDenied` — burst 1 policy: first allowed, second denied with `retry_after > 0`.
- `TestGRPCErrorCodes` — table: unknown policy → `NotFound`; empty key → `InvalidArgument`; fail-closed backend → `Unavailable`.
- `TestGRPCHealth` — `Check` returns `SERVING` with a healthy stub, `NOT_SERVING` when ping fails.
- `TestHTTPAndGRPCAgree` — same sequence through both transports on a shared memory store yields identical decisions.
**Acceptance:** `go test -race ./internal/grpcapi/ ./internal/server/`
**Done when:** bufconn tests pass and a real loopback listener started by `server.Run` answers gRPC requests; no grpcurl dependency.

---

## M5 — Observability, auth, fail mode (4 h)

### - [x] M5.1 Prometheus metrics (FR-13)
**Files:** `internal/metrics/metrics.go`, `internal/metrics/metrics_test.go`; instrument `service`, `httpapi`, `grpcapi`, `memory` gauge via a callback
**Signatures:**
```go
type Metrics struct { /* collectors */ }
func New(reg prometheus.Registerer) *Metrics
func (m *Metrics) ObserveDecision(policy string, alg ratelimit.Algorithm, result string)
func (m *Metrics) ObserveBackend(backend string, alg ratelimit.Algorithm, d time.Duration, err error)
func (m *Metrics) ObserveRequest(transport, code string, d time.Duration)
func (m *Metrics) Handler(g prometheus.Gatherer) http.Handler
```
Names and labels exactly as ARCHITECTURE §8. A nil `*Metrics` is safe to call (no-op).
**Tests:**
- `TestDecisionCounter` — `testutil.ToFloat64` after 2 allowed + 1 denied.
- `TestBackendErrorKinds` — timeout vs. other error vs. `ErrCapacity` map to the right `kind`.
- `TestNilMetricsIsNoop` — calling methods on nil does not panic.
- `TestMetricsEndpointExposesNames` — scrape `/metrics`, all five metric names present, no `key` label anywhere.
**Acceptance:** `go test -race ./internal/metrics/ ./internal/service/ ./internal/httpapi/`
**Done when:** tests pass.

### - [x] M5.2 Structured logging (NFR-12)
**Files:** `cmd/ratelimitd/main.go`, `internal/httpapi/middleware.go`, `internal/server/server.go`
**Behaviour:** `slog.NewJSONHandler(os.Stderr)` with configured level; request log at `debug` includes policy and
latency; key only at `debug`; startup log lists policies, backend type and whether auth is enabled (never the token).
**Tests:**
- `TestRequestLogOmitsKeyAtInfo` — handler with a buffer-backed logger at `info`: output does not contain the key string.
- `TestStartupLogNeverContainsToken` — server constructed with token `"s3cret-test"`: log buffer lacks it.
**Acceptance:** `go test -race ./internal/...`
**Done when:** tests pass.

### - [x] M5.3 Bearer-token auth (FR-15)
**Files:** `internal/auth/auth.go`, `internal/auth/auth_test.go`; HTTP middleware + gRPC interceptor use it
**Signatures:**
```go
func Check(header, token string) bool                 // "Bearer <token>", constant-time; empty token → always true
func HTTPMiddleware(token string, next http.Handler) http.Handler // applies to /v1/* only
func UnaryInterceptor(token string) grpc.UnaryServerInterceptor  // skips grpc.health.v1 and reflection
```
**Tests:**
- `TestCheck` — table: correct, wrong, missing "Bearer ", different length, empty configured token.
- `TestHTTPMiddlewareProtectsOnlyV1` — `/v1/check` 401 without token; `/healthz` and `/metrics` 200.
- `TestGRPCInterceptor` — missing metadata → `Unauthenticated`; health check passes without a token.
**Acceptance:** `go test -race ./internal/auth/ ./internal/httpapi/ ./internal/grpcapi/`
**Done when:** tests pass.

### - [x] M5.4 Fail-mode end-to-end (FR-14)
**Files:** `internal/server/server_test.go` (extend)
**Tests:**
- `TestFailOpenWhenRedisDies` — miniredis backend; close miniredis; `/v1/check` → 200 `allowed:true, degraded:true`; `ratelimitd_decisions_total{result="degraded"}` incremented; `/readyz` → 503.
- `TestFailClosedWhenRedisDies` — same with `deny` → 503 `unavailable`.
**Acceptance:** `go test -race ./internal/server/`
**Done when:** tests pass.

---

## M6 — Packaging and load tests (4 h)

### - [x] M6.1 Dockerfile (NFR-10)
**Files:** `Dockerfile`, `.dockerignore`
**Behaviour:** multi-stage: `golang:<stable>-alpine` builder with `CGO_ENABLED=0 -trimpath -ldflags="-s -w"`, copy into
`gcr.io/distroless/static-debian12:nonroot`; `EXPOSE 8080 9090`; config copied to `/etc/ratelimitd/config.yaml`.
**Tests:** none (image).
**Acceptance:** `docker build -t ratelimitd:dev . && docker image inspect ratelimitd:dev --format '{{.Size}}'` (< 30 MB) `&& docker run --rm ratelimitd:dev -h`
**Done when:** image builds, is < 30 MB and runs as non-root.

### - [x] M6.2 docker-compose stack (FR-16)
**Files:** `docker-compose.yml`, `deploy/prometheus.yml`, `configs/ratelimitd.compose.yaml`
**Behaviour:** services `redis` (`redis:8.2-alpine`, healthcheck `redis-cli ping`), `ratelimitd-a` (ports 8081/9091),
`ratelimitd-b` (8082/9092), both `depends_on: redis: condition: service_healthy`, sharing Redis; `prometheus`
(`prom/prometheus`, port 9095) scraping both. No secrets in the file; optional password through `${RATELIMITD_REDIS_PASSWORD:-}`.
**Tests:** manual smoke script in the acceptance command.
**Acceptance:** `docker compose up -d --build && curl -fsS localhost:8081/readyz && curl -fsS localhost:8082/readyz && docker compose down`
**Done when:** both replicas become ready; Prometheus shows both targets UP.

### - [x] M6.3 k6 load tests (FR-17, NFR-02, NFR-04)
**Files:** `loadtest/k6/http.js`, `loadtest/k6/grpc.js`, `loadtest/k6/distributed.js`, `loadtest/README.md`
**Behaviour:**
- `http.js` — constant arrival rate (default 2 000 req/s for 30 s) over 10 000 random keys; thresholds `http_req_failed < 1%`, `p(99) < 10ms`; writes summary JSON to `loadtest/results/`.
- `grpc.js` — same via k6 `k6/net/grpc` with the proto file.
- `distributed.js` — two scenarios hitting replica A and B on **one** key with a policy of burst N; a custom counter of allowed responses; threshold `allowed_total <= N` (proves NFR-02).
- Run with the official `grafana/k6` image so nothing needs installing: `docker run --rm --network host -v $PWD/loadtest:/loadtest grafana/k6 run /loadtest/k6/http.js`.
**Tests:** the k6 thresholds are the tests.
**Acceptance:** with the stack up: `make loadtest` (runs the three scripts) exits 0.
**Done when:** all thresholds pass locally; numbers recorded for M8.

---

## M7 — CI and release (3 h)

### - [x] M7.1 CI workflow (NFR-07, NFR-08) — file written and linted, CI run UNVERIFIED until pushed
**Files:** `.github/workflows/ci.yml`
**Behaviour:** on push and pull request; jobs:
1. `lint` — `actions/setup-go` with `go-version-file: go.mod`, `golangci/golangci-lint-action`.
2. `test` — `go test -race -coverprofile=coverage.out ./...`; fail if `ratelimit/...` coverage < 80 % (small script in Makefile `cover-check`).
3. `integration` — `go test -race -tags integration ./...` (Docker is available on `ubuntu-latest`).
4. `proto` — `bufbuild/buf-action` lint + `make proto && git diff --exit-code gen/`.
5. `docker` — `docker build .` (no push).
6. `secrets` — `gitleaks/gitleaks-action` (free for personal accounts).
Cache Go modules; set `permissions: contents: read`; pin actions to major versions.
**Acceptance:** push a branch → all six jobs green on GitHub.
**Done when:** CI badge in README is green.

### - [ ] M7.2 Release workflow (workflow written and linted; waits for the user to push a tag)
**Files:** `.github/workflows/release.yml`
**Behaviour:** on tag `v*`: build and push `ghcr.io/nadarallen/ratelimitd:{tag,latest}` with `docker/build-push-action`
using `GITHUB_TOKEN` (`permissions: packages: write`), multi-arch `linux/amd64,linux/arm64`. GHCR is free for public images.
**Acceptance:** `git tag v0.1.0 && git push --tags` → image visible under the repo's Packages; `docker pull` works anonymously.
**Done when:** image published and package visibility set to public.

---

## M8 — Benchmarks, demo and README (4 h)

### - [x] M8.1 Go micro-benchmarks (FR-18, NFR-04)
**Files:** `ratelimit/memory/bench_test.go`, `ratelimit/redisstore/bench_test.go` (miniredis and, under `integration`, real Redis), `ratelimit/algo/bench_test.go`
**Benchmarks:** `BenchmarkAlgo/{token_bucket,gcra,sliding_window_log}`, `BenchmarkMemory/{alg}/{single_key,many_keys}` (with `b.RunParallel`), `BenchmarkRedis/{alg}` (real Redis, integration tag).
**Acceptance:** `go test -run '^$' -bench . -benchmem ./ratelimit/...`
**Done when:** results pasted into the README benchmark table with machine/CPU and Go version noted.

### - [ ] M8.2 Demo & README screenshots
**Files:** `docs/images/*.png`, `README.md`, `scripts/demo.sh`
**Behaviour:** `scripts/demo.sh` starts the stack, fires a burst at both replicas with `curl`, and prints allowed/denied counts.
Capture: (1) terminal showing the demo output, (2) Prometheus graph of `rate(ratelimitd_decisions_total[1m])` by result,
(3) k6 summary for `distributed.js`. Update README: replace "planned" usage with real, tested commands; fill the
benchmark section with measured numbers (no invented numbers); change the status line; add the CI badge.
**Acceptance:** `bash scripts/demo.sh` runs cleanly on a fresh clone with only Docker installed; every command in the README was executed.
**Done when:** README shows real screenshots and numbers; status line updated to "MVP complete".

---

## Stretch milestones (after MVP)

### - [ ] S1 Envoy external rate-limit mode (ST-01) — 8 h
**Files:** `internal/envoyrls/server.go`, `internal/envoyrls/server_test.go`, config `envoy:` section, `deploy/envoy/envoy.yaml`, compose profile `envoy`
**Behaviour:** ARCHITECTURE §7.3, using `github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3`.
**Tests:** `TestShouldRateLimitOverLimit`, `TestShouldRateLimitUnmatchedDescriptorIsOK`, `TestHitsAddendIsCost`, `TestDescriptorStatusesOrdered` (bufconn); compose smoke test: Envoy in front of a dummy upstream returns 429 after the burst.
**Acceptance:** `go test -race ./internal/envoyrls/ && docker compose --profile envoy up -d && scripts/envoy-smoke.sh`

### - [ ] S2 NGINX `auth_request` integration (ST-02) — 3 h
**Files:** `internal/httpapi/authz.go` + tests, `deploy/nginx/nginx.conf`, compose profile `nginx`
**Tests:** `TestAuthzAllowed204`, `TestAuthzDenied403WithRetryAfter`, `TestAuthzMissingKeyHeader400`.
**Acceptance:** `go test -race ./internal/httpapi/ -run Authz` + smoke script returns 429 from NGINX after the burst.

### - [ ] S3 Redis-clock mode (ST-03) — 3 h
Config `backend.redis.clock: caller|redis`; scripts call `redis.call('TIME')` when `now_us` is `-1`.
**Tests:** `TestIntegrationRedisClockIgnoresCallerSkew` (two stores whose fake clocks differ by 5 s jointly allow exactly the burst).

### - [ ] S4 Admin API and hot reload (ST-04, ST-05) — 3 h
`POST /v1/reset`, `GET /v1/policies` (token required even if empty token → disabled), `SIGHUP` reloads policies atomically (`atomic.Pointer`).
**Tests:** `TestResetClearsKey`, `TestPoliciesRequiresToken`, `TestReloadSwapsPoliciesWithoutDroppingRequests`.

### - [ ] S5 Free public demo deployment (ST-06) — 2 h
Render free web service from the GHCR image, memory backend, demo token from Render's env settings. Re-check the free
tier first; if a card is requested, skip and record that in this plan. Add the URL to the README with the cold-start caveat.

### - [ ] S6 Extras (ST-07, ST-08) — 3 h
Sliding-window counter algorithm (+ conformance scenarios, README accuracy comparison vs. the log); Redis Cluster test with
`redis.NewClusterClient` (testcontainers cluster image).

---

## Open issues
_Coding agents: record blockers or disagreements with the design here instead of working around them._
- **M1.5 `FuzzGCRAInvariants` vs §4 `EmissionInterval()`:** ARCHITECTURE §4 defines `T = max(1, Period_us / Rate)` (integer floor division). When `Rate` does not divide `Period_us` (for example `Rate=1500, Period=2ms` gives `T=1µs`), `Period_us / T` exceeds `Rate`, so GCRA allows up to `burst + Period_us/T` units within `Period`, making `total allowed cost in any Period <= burst + rate` mathematically impossible for arbitrary valid limits. Kept the §4 `T` formula untouched and asserted `<= burst + Period_us/T` over `Period` (and `<= burst + rate` over `Rate*T`); decide whether GCRA should restrict `Rate` vs `Period_us` or accept truncated `T` semantics.
  - Resolved: T = ceil, Rate ≤ Period_us for GCRA
