# Requirements — ratelimitd

IDs are stable: never renumber or reuse one. A dropped requirement is marked **Withdrawn** with a reason,
not deleted. Tasks in `docs/plans/IMPLEMENTATION_PLAN.md` reference these IDs.

## MVP scope

### Functional

| ID | Requirement | Milestone |
|---|---|---|
| FR-01 | The library exposes one `ratelimit.Limiter` interface: `Allow(ctx, key, limit, cost) (Decision, error)`. | M1 |
| FR-02 | Token-bucket algorithm: capacity `Burst`, refill `Rate` tokens per `Period`, consumes `cost` tokens. | M1 |
| FR-03 | GCRA algorithm with token-bucket-equivalent semantics, storing a single timestamp (TAT) per key. | M1 |
| FR-04 | Sliding-window-log algorithm: at most `Rate` hits in any rolling `Period`, exact (no approximation). | M1 |
| FR-05 | Every decision returns `Allowed`, `Limit`, `Remaining`, `RetryAfter` (0 when allowed) and `ResetAfter`. | M1 |
| FR-06 | In-memory backend: concurrency-safe, sharded, idle keys expire, bounded by a configurable key cap. | M1 |
| FR-07 | Redis backend: each decision is one atomic Lua script call (`EVALSHA`), safe for many service replicas sharing one Redis. | M2 |
| FR-08 | Both backends give identical decisions for identical inputs, proven by one shared conformance test suite. | M1–M2 |
| FR-09 | Limits are defined server-side as named **policies** in a YAML config file; clients reference a policy by name and cannot set their own limits. | M3 |
| FR-10 | HTTP API: `POST /v1/check` returns the decision as JSON and sets `RateLimit-*` / `Retry-After` headers. | M3 |
| FR-11 | gRPC API: `ratelimitd.v1.RateLimitService/Check` with the same semantics as FR-10, plus the standard gRPC health service. | M4 |
| FR-12 | Health endpoints: `GET /healthz` (liveness) and `GET /readyz` (backend reachable). | M3 |
| FR-13 | Prometheus metrics on `GET /metrics`: decisions by policy/algorithm/result, backend latency and errors, request latency by transport. | M5 |
| FR-14 | Configurable behaviour when the backend fails: `on_backend_error: allow` (fail-open, default) or `deny` (fail-closed); degraded decisions are flagged and counted. | M5 |
| FR-15 | Optional shared bearer token for HTTP and gRPC, read from `RATELIMITD_API_TOKEN`; metrics and health stay unauthenticated. | M5 |
| FR-16 | `docker compose up` starts Redis, two `ratelimitd` replicas sharing it, and Prometheus. | M6 |
| FR-17 | k6 load-test scripts for HTTP and gRPC, including a distributed-correctness scenario across both replicas. | M6 |
| FR-18 | Go micro-benchmarks for each algorithm × backend; results recorded in the README benchmark section. | M8 |

### Non-functional

| ID | Requirement | Target |
|---|---|---|
| NFR-01 | Correctness under concurrency: with N goroutines racing on one key, the number allowed never exceeds the limit. | Tested with `-race`, both backends |
| NFR-02 | Distributed correctness: two service replicas sharing Redis never jointly allow more than the limit. | Integration test + k6 scenario |
| NFR-03 | Deterministic tests: algorithms take time from an injected `clock.Clock`; no `time.Sleep` in unit tests. | All unit tests |
| NFR-04 | Latency: in-memory `Allow` p99 under 5 µs; service HTTP `check` p99 under 5 ms against local Redis. | Measured in M8, recorded, not gated |
| NFR-05 | Bounded resources: memory backend key cap; Redis keys always carry a TTL; request body ≤ 4 KiB; key ≤ 256 bytes. | Unit tests |
| NFR-06 | Test coverage of `ratelimit/...` packages ≥ 80 %. | CI report |
| NFR-07 | CI on GitHub Actions: lint, unit tests with `-race`, integration tests against real Redis, Docker build. | Every push/PR |
| NFR-08 | No secrets in the repo; credentials only from environment variables. | CI secret scan (gitleaks) |
| NFR-09 | $0 to build, test, run and demo: only free/open-source dependencies and free tiers that need no card. | — |
| NFR-10 | Container image: static binary, distroless, non-root, under 30 MB. | M6 |
| NFR-11 | Graceful shutdown: on SIGTERM stop accepting, drain in-flight requests (≤ 10 s), close backend. | M3 |
| NFR-12 | Structured JSON logs via `log/slog`; rate-limit keys never logged at `info`. | M5 |

## Stretch goals (after MVP)

| ID | Requirement | Milestone |
|---|---|---|
| ST-01 | Envoy external rate-limit mode: implement `envoy.service.ratelimit.v3.RateLimitService/ShouldRateLimit`, mapping domain + descriptors to policies. | S1 |
| ST-02 | NGINX integration via `auth_request` against `GET /v1/authz`, with an example `nginx.conf` in docker-compose. | S2 |
| ST-03 | Redis-clock mode: the Lua scripts read `TIME` from Redis instead of the caller's clock, removing cross-replica clock skew. | S3 |
| ST-04 | Admin API: `POST /v1/reset` (clear a key) and `GET /v1/policies`, protected by the API token. | S4 |
| ST-05 | Hot reload of policies on `SIGHUP`. | S4 |
| ST-06 | Free public demo deployment (Render free web service with the in-memory backend), if still available without a card. | S5 |
| ST-07 | Sliding-window **counter** (approximate, O(1) memory) as a fourth algorithm, compared against the log in the README. | S6 |
| ST-08 | Redis Cluster support (hash-tagged keys, cluster client) with an integration test. | S6 |

## Out of scope
- A UI or dashboard beyond Prometheus' own.
- Peer-to-peer coordination without a shared store (Gubernator-style).
- Multi-region or eventually-consistent global limits.
- Billing-grade quota accounting (monthly quotas, persistence guarantees beyond Redis').

## Change log
- 2026-12-15: Initial requirements (MVP + stretch).
