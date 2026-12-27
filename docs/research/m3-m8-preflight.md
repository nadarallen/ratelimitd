# M3–M8 pre-flight research

> **Summary (researched 2026-12-23; every source below was accessed that day)**
> - The stack in ADR 0001 is sound. No library swap is needed, and Go 1.27.5 is the current, patched release.
> - Three plan details are out of date: distroless **Debian 12 builds were removed**, `ubuntu-latest` is now 26.04, and
>   Node 20 actions no longer run. "Pin to major versions" is also weaker than GitHub's own advice (full commit SHA).
> - One licence conflict: `redis:7.4` is not open source (RSALv2/SSPLv1), but AGENTS.md requires open source. Needs a decision.
> - Four modules in `go.mod` match advisories. None is in the default build; three reach only integration tests.
> - Main code traps: go-redis can re-run a script after a lost reply, `GracefulStop` has no deadline, and
>   `encoding/json` accepts duplicate keys and trailing data.

**Decision this feeds:** what the Antigravity briefs for M3–M8 must change or pin.
Labels: **[F]** sourced fact, **[T]** tested or inspected here, **[I]** inference. Dates are publication dates.

## 1. Go toolchain

- **[F]** Stable releases are `go1.27.5` and `go1.26.12` ([go.dev/dl](https://go.dev/dl/?mode=json)). `go.mod` already has
  `go 1.27.0` and `toolchain go1.27.5`.
- **[F]** 1.27.5 (2026-12-08) has six security fixes ([announcement](https://openwall.com/lists/oss-security/2026/12/08/7)).
  The most relevant is [GO-2026-7038](https://osv.dev/vulnerability/GO-2026-7038) / CVE-2026-97050: `encoding/json` uses
  excessive memory on malicious input, which `/v1/check` would expose. OSV lists no advisory for 1.27.5.
- **[I]** Keep the `toolchain` line. With only `go 1.27.0`, a build could use an unpatched 1.27.x. The Docker builder should
  name the patch version too: `golang:1.27.5-alpine` exists ([Docker Hub](https://hub.docker.com/_/golang/tags), 2026-12-17).
- **[F]** `encoding/json` now runs on the v2 implementation. Behaviour is kept, but **error text may differ**
  ([Go 1.27 notes](https://go.dev/doc/go1.27), 2026-08-19). Do not put raw decoder messages in golden files.
- **[F]** New `httptest.NewTestServer` uses an in-memory network and works with `testing/synctest` (same notes). It suits
  `TestServerGracefulShutdown`, where `time.Sleep` is banned.

## 2. Library versions and advisories

| Module | In `go.mod` | Latest (date) | Note |
|---|---|---|---|
| `redis/go-redis/v9` | v9.24.1 | [v9.24.1](https://github.com/redis/go-redis/releases/tag/v9.24.1) (2026-11-27) | current |
| `alicebob/miniredis/v2` | v2.41.0 | [v2.41.0](https://github.com/alicebob/miniredis/releases/tag/v2.41.0) (2026-11-25) | current |
| `testcontainers-go` | v0.45.0 | [v0.45.0](https://github.com/testcontainers/testcontainers-go/releases/tag/v0.45.0) (2026-11-05) | current |
| `go.yaml.in/yaml/v3` | v3.0.5, indirect | [v3.0.6](https://proxy.golang.org/go.yaml.in/yaml/v3/@latest) (2026-10-13) | becomes direct in M3 |
| `google.golang.org/grpc` | not yet | [v1.86.0](https://github.com/grpc/grpc-go/releases/tag/v1.86.0) (2026-12-11) | M4 |
| `google.golang.org/protobuf` | not yet | [v1.36.12](https://proxy.golang.org/google.golang.org/protobuf/@latest) (2026-08-10) | matches installed `protoc-gen-go` |
| `prometheus/client_golang` | not yet | [v1.25.0](https://github.com/prometheus/client_golang/releases/tag/v1.25.0) (2026-10-08) | M5; its breaking changes are only in `api/prometheus/v1` |

**[F]** OSV returns no advisories for any "latest" version in this table ([OSV API](https://api.osv.dev/v1/query)).

### Advisories matching the current `go.mod`
**[T]** All 55 required modules were sent to OSV. "Reach" comes from `go list -deps -test`, with and without `-tags integration`.

| Module | Advisory (date) | Fixed in | Reach |
|---|---|---|---|
| `klauspost/compress` v1.18.7 | [GO-2026-6865](https://osv.dev/vulnerability/GO-2026-6865), CVE-2026-116591: zstd panic (2026-11-05) | v1.20.2 | integration tests only |
| `otel` v1.44.0 | [GO-2026-6975](https://osv.dev/vulnerability/GO-2026-6975), CVE-2026-128086: baggage parsing (2026-11-23) | v1.47.0 | integration tests only |
| `otel/trace` v1.44.0 | [GO-2026-6974](https://osv.dev/vulnerability/GO-2026-6974), CVE-2026-128085: length-limit bypass (2026-11-23) | v1.47.0 | integration tests only |
| `x/crypto` v0.58.0 | [GO-2026-5932](https://osv.dev/vulnerability/GO-2026-5932): `openpgp` unmaintained (2026-07-07) | no fix for `openpgp` itself | `openpgp` is not imported |

- **[I]** No production exposure today. Bump the first three so that a CI scan starts clean.
- **[F]** M4 adds a new one: grpc v1.86.0 requires `golang.org/x/net v0.60.0` ([go.mod](https://proxy.golang.org/google.golang.org/grpc/@v/v1.86.0.mod)),
  which has four advisories. [GO-2026-7051](https://osv.dev/vulnerability/GO-2026-7051) (IDNA CPU use) and
  [GO-2026-7052](https://osv.dev/vulnerability/GO-2026-7052) (both 2026-12-08) are fixed in v0.64.0, which OSV reports clean.
  After adding grpc, run `go get golang.org/x/net@latest` ([v0.65.0](https://proxy.golang.org/golang.org/x/net/@latest), 2026-12-09).
- **[F]** client_golang requires `klauspost/compress v1.20.1`, which is also affected, but links it only if you import
  [`promhttp/zstd`](https://github.com/prometheus/client_golang/blob/v1.25.0/prometheus/promhttp/zstd/zstd.go) (v1.25.0, 2026-10-08). Do not import it.
- **Not run:** `govulncheck` is not installed and the brief forbids installing. The table is module and package level, not call-graph level.

### YAML v3 or v4
**[F]** v4.0.0 went stable on 2026-11-04. The v3 API is frozen and gets security fixes only
([release notes](https://github.com/yaml/go-yaml/releases/tag/v4.0.0)). v4 keeps the classic API, including `NewDecoder`.
**[I]** Stay on v3 for the MVP: ADR 0001 names it, it is already in the graph, and this config needs nothing from v4.

## 3. Redis client and Lua

- **[F] Double charge on retry.** go-redis defaults to 3 retries ([options.go](https://github.com/redis/go-redis/blob/v9.24.1/options.go))
  and retries on EOF ([error.go](https://github.com/redis/go-redis/blob/v9.24.1/error.go), both v9.24.1, 2026-11-27). It does not retry once the context deadline has passed.
  **[I]** If Redis runs the script and the connection drops before the reply, the retry consumes the cost again. It only ever
  under-grants, so NFR-01/02 hold. `MaxRetries: -1` gives exactly one attempt, but every brief connection error then goes
  to fail-open or fail-closed. Recommended for a 50 ms budget; whichever is chosen, document it.
- **[F] Cancellation gap.** With `ContextTimeoutEnabled`, deadlines work, but a plain `cancel()` does not interrupt a blocked read
  ([issue 4079](https://github.com/redis/go-redis/issues/4079), open, 2026-10-09). **[T]** `Store.Allow` always sets a deadline, so the wait is
  bounded by `timeout`. No action beyond keeping that flag.
- **[F] Dialling.** Defaults are a 5 s `DialTimeout` and 5 attempts, and the background dial can outlive the command's deadline (options.go, above).
  **[I]** Set `DialTimeout` (about 1 s) and `DialerRetries: 1` in the server so startup against a closed port fails quickly.
- **[F] Cluster (stretch S6).** `ClusterClient.ScriptLoad` loads on every shard
  ([source](https://github.com/redis/go-redis/blob/v9.24.1/osscluster_commands.go), 2026-11-27). The scripts use one key each, so there is no
  cross-slot risk. **[I]** A node added later lacks the scripts until the `EVAL` fallback runs. Not an MVP concern.
- **rueidis** v1.0.81 (2026-12-17, [proxy](https://proxy.golang.org/github.com/redis/rueidis/@latest)) is active, but nothing found justifies reopening the ADR.

### Redis server image: licence conflict
| Image | Licence | Support |
|---|---|---|
| `redis:7.4-alpine` (plan, and `integration_test.go:26`) | [RSALv2 or SSPLv1](https://github.com/redis/redis/blob/7.4.12/LICENSE.txt) | 7.4.12 (2026-10-26); EOL 2029-12 |
| `redis:8.2-alpine` | [adds AGPLv3 from Redis 8](https://github.com/redis/redis/blob/8.12.2/LICENSE.txt) | 8.2.13 (2026-12-08); EOL 2030-09 |
| `redis:8.12-alpine` | same as 8.2 | [8.12.2](https://github.com/redis/redis/releases/tag/8.12.2) (2026-12-08), security release; newest line |
| `valkey/valkey:9.2-alpine` | [BSD-3-Clause](https://github.com/valkey-io/valkey) | [9.2.2](https://github.com/valkey-io/valkey/releases/tag/9.2.2) (2026-12-09) |

EOL dates: [endoflife.date source](https://github.com/endoflife-date/endoflife.date/blob/master/products/redis.md). Redis calls 8.2 an
"extended release" with 5 years of fixes ([version policy](https://redis.io/docs/latest/operate/oss_and_stack/install/version-mgmt/), undated page).

**[I]** RSALv2 and SSPLv1 are not OSI-approved, so 7.4 conflicts with "every dependency must be free and open source". Recommend
`redis:8.2-alpine`: AGPL option, longest support, and unmodified server use does not affect this project's licence. Valkey is
the choice if AGPL is unwelcome. **Unverified:** the integration suite has not been run on either.

## 4. HTTP and gRPC service (M3–M5)

- **[T] JSON decoding on Go 1.27.5.** With `DisallowUnknownFields` and `MaxBytesReader`:
  - `{"policy":"a","policy":"b"}` is accepted and the last value wins.
  - `{"policy":"a"} {"y":1}` is accepted; the trailing data is ignored unless you check for it.
  - `{"POLICY":"a"}` matches `policy`, because v1 ignores case.
  - An oversized body returns `*http.MaxBytesError` through `errors.As`, so 413 can be told apart from 400.
- **[F]** `encoding/json/v2` rejects duplicate names and invalid UTF-8 by default ([Go 1.27 notes](https://go.dev/doc/go1.27)).
  **[I]** The smallest fix is to stay on v1 and require a second `Decode` to return `io.EOF`. v2 with
  `RejectUnknownMembers(true)` is stricter and still standard library; worth considering for a new endpoint.
- **[I]** The timeouts in ARCHITECTURE §7.1 (5/10/10/60 s) are sound. Go still sets none by default, so all four must be set explicitly.
  The server is plain HTTP/1.1, so the new HTTP/2 priority behaviour in 1.27 does not apply.
- **[F] gRPC shutdown.** `GracefulStop` blocks until all RPCs finish and takes no deadline
  ([server.go](https://github.com/grpc/grpc-go/blob/v1.86.0/server.go), 2026-12-11). Run it beside a timer and call `Stop()` at `shutdown_timeout`.
  `Stop()` during `GracefulStop()` was fixed in [v1.85.0](https://github.com/grpc/grpc-go/releases/tag/v1.85.0) (2026-10-27), so use that or later.
- **[F]** gRPC accepts 4 MiB messages by default (server.go, above). **[I]** Set `grpc.MaxRecvMsgSize(4096)` to match the 4 KiB HTTP limit (NFR-05).
- **[F] Rate-limit headers.** [Draft 12](https://www.ietf.org/archive/id/draft-ietf-httpapi-ratelimit-headers-12.txt) (2026-11-20) defines
  `RateLimit` and `RateLimit-Policy`, for example `RateLimit: "default";a=50;w=30`, not the plan's `RateLimit-Limit/Remaining/Reset`.
  It is still a draft and its parameters keep changing. **[I]** Keep the plan's headers, but do not claim they follow the IETF draft.

## 5. Packaging and load tests (M6)

- **[F] Distroless.** Debian 12 builds were [removed on 2026-09-10](https://github.com/GoogleContainerTools/distroless/commits/main/README.md).
  The [README](https://github.com/GoogleContainerTools/distroless#what-images-are-available) lists only `-debian13` and says other tags are no longer updated.
  Use `gcr.io/distroless/static-debian13:nonroot`. The Debian 12 tag may still pull, so the build would pass on a stale base.
- **[F] Multi-arch.** Docker recommends cross-compiling over emulation where possible
  ([docs](https://docs.docker.com/build/building/multi-platform/), undated). Use `FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine` with
  `GOOS=$TARGETOS GOARCH=$TARGETARCH`. `setup-qemu-action` is then unnecessary, since the final stage only copies files.
- **[F] k6 is now v2** ([v2.4.0](https://github.com/grafana/k6/releases/tag/v2.4.0), 2026-11-12). [v2.0.0](https://github.com/grafana/k6/releases/tag/v2.0.0) (2026-05-11)
  removed `--no-summary`, `--summary-mode=legacy` and the `externally-controlled` executor. The plan uses none of these.
  Pin `grafana/k6:2.4.0` ([Docker Hub](https://hub.docker.com/r/grafana/k6/tags), tag pushed 2026-11-12).
- **[F]** The k6 image runs as UID 12345 ([Dockerfile](https://github.com/grafana/k6/blob/master/Dockerfile)). **[I]** Writing the summary to the mounted
  `loadtest/results/` will fail with a permission error unless `docker run` gets `--user "$(id -u):$(id -g)"`.
- **[F]** Prometheus is at [v3.17.0](https://github.com/prometheus/prometheus/releases/tag/v3.17.0) (2026-12-11). Pin `prom/prometheus:v3.17.0`, not `latest`.

## 6. CI and release (M7)

- **[F] Runner.** `ubuntu-latest` moved to 26.04 between 2026-10-19 and 2026-11-19
  ([changelog](https://github.blog/changelog/2026-09-17-ubuntu-26-generally-available-and-latest-migration), 2026-09-17). The
  [image](https://github.com/actions/runner-images/blob/main/images/ubuntu/Ubuntu2604-Readme.md) has Docker 29.4.2, Compose 5.1.3 and Go 1.27.5, so
  testcontainers has a Docker daemon. Use `runs-on: ubuntu-26.04` for repeatable runs.
- **[F] Node 20 is gone** from runners ([changelog](https://github.blog/changelog/2026-09-23-node-20-is-no-longer-available-in-github-actions), 2026-09-23).
  `gitleaks-action@v2` uses it and will not run. **[T]** Every version below declares `node24`.
- **[F] Pin by SHA.** GitHub advises a full-length commit SHA ([secure use](https://docs.github.com/en/actions/reference/security/secure-use), undated).
  In March 2026 attackers force-pushed most `trivy-action` version tags ([Snyk](https://snyk.io/articles/trivy-github-actions-supply-chain-compromise)).

| Action | Version (date) | Commit SHA |
|---|---|---|
| `actions/checkout` | [v7.0.1](https://github.com/actions/checkout/releases/tag/v7.0.1) (2026-07-20) | `3d3c42e5aac5ba805825da76410c181273ba90b1` |
| `actions/setup-go` | [v7.1.0](https://github.com/actions/setup-go/releases/tag/v7.1.0) (2026-11-17) | `d8cbb8045d7f43706b9177cceb36c1f91a6644d5` |
| `golangci/golangci-lint-action` | [v10.0.0](https://github.com/golangci/golangci-lint-action/releases/tag/v10.0.0) (2026-12-19) | `7ea8a6a1a5d2fe712d3dd4b2c555144a110eb5b6` |
| `bufbuild/buf-action` | [v1.7.0](https://github.com/bufbuild/buf-action/releases/tag/v1.7.0) (2026-11-03) | `37ac33d8960807670a6e9719080e885197b09cc6` |
| `gitleaks/gitleaks-action` | [v3.0.0](https://github.com/gitleaks/gitleaks-action/releases/tag/v3.0.0) (2026-05-30) | `e0c47f4f8be36e29cdc102c57e68cb5cbf0e8d1e` |
| `docker/setup-buildx-action` | [v4.4.1](https://github.com/docker/setup-buildx-action/releases/tag/v4.4.1) (2026-09-16) | `f87e5991a6d7451dcb8d9637bfbc97413f497069` |
| `docker/login-action` | [v4.8.0](https://github.com/docker/login-action/releases/tag/v4.8.0) (2026-11-05) | `8aa5831fb8d48d8f76594c7ddde61ae58019f550` |
| `docker/metadata-action` | [v6.2.0](https://github.com/docker/metadata-action/releases/tag/v6.2.0) (2026-07-02) | `dc802804100637a589fabce1cb79ff13a1411302` |
| `docker/build-push-action` | [v7.4.0](https://github.com/docker/build-push-action/releases/tag/v7.4.0) (2026-09-15) | `c3c9e263c25d99ce0380d002d59b67737d91b0dc` |
| `actions/attest` | [v4.2.2](https://github.com/actions/attest/releases/tag/v4.2.2) (2026-08-04) | `1e69f48acb82d1966a394da916b4c1698aa569d6` |
| `golang/govulncheck-action` | [v1.1.0](https://github.com/golang/govulncheck-action/releases/tag/v1.1.0) (2026-07-10) | `032d45514ae346b1db93c04b0c90b841c370344f` |

- **golangci-lint:** set `version: v2.16.0` ([2026-12-09](https://github.com/golangci/golangci-lint/releases/tag/v2.16.0)), which matches the local binary.
  Action v10.0.0 is four days old; v9 also runs on Node 24 if v10 misbehaves.
- **buf-action:** by default it runs `buf push` on pushes and comments on PRs
  ([README](https://github.com/bufbuild/buf-action), v1.7.0, 2026-11-03). Under `contents: read`, use `setup_only: true` with `version: 1.76.0`, then `buf lint`.
- **gitleaks-action:** needs `fetch-depth: 0` and `GITHUB_TOKEN`; no licence key for personal accounts
  ([README](https://github.com/gitleaks/gitleaks-action), v3.0.0, 2026-05-30). The action has its own non-MIT licence; the
  [gitleaks CLI](https://github.com/gitleaks/gitleaks) is MIT, so running its image avoids the question.
- **govulncheck:** absent from the plan's six jobs. The action installs `govulncheck@latest` and does its own checkout and setup-go
  ([action.yml](https://github.com/golang/govulncheck-action/blob/v1.1.0/action.yml)). **[I]** Running
  `go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...` ([v1.11.0](https://proxy.golang.org/golang.org/x/vuln/@latest), 2026-12-10) in the lint job is simpler and pinned.
- **Provenance:** `actions/attest` replaces `attest-build-provenance` for new workflows
  ([v4.0.0 notes](https://github.com/actions/attest-build-provenance/releases/tag/v4.0.0), 2026-02-25). It is free for public repositories
  ([README](https://github.com/actions/attest-build-provenance)). `slsa-github-generator` is
  [archived](https://github.com/slsa-framework/slsa-github-generator) and recommends GitHub attestations instead.
- **GoReleaser** ([v2.20.7](https://github.com/goreleaser/goreleaser/releases/tag/v2.20.7), 2026-12-22): **[I]** skip. M7.2 ships one image, which
  `build-push-action` already covers. Reconsider if downloadable binaries are wanted.

## 7. Unknowns
- `govulncheck` call-graph results, and the integration suite on Redis 8.2 or Valkey.
- No workflow, Dockerfile or k6 script exists yet, so nothing in sections 5–6 was run.
- The search for Go 1.27 `net/http` regressions was brief and found no confirmed server-side bug. Recheck when 1.27.6 ships.

## Recommendations for the brief
1. **adopt (M3):** Build the Redis client with `ContextTimeoutEnabled: true`, `MaxRetries: -1`, `DialTimeout: 1s`, `DialerRetries: 1`; comment that a retried script can charge twice.
2. **adopt (M3):** Reject trailing JSON (second `Decode` must return `io.EOF`), map `*http.MaxBytesError` to 413, return our own error messages, and set all four server timeouts. Keep `toolchain go1.27.5`; use `yaml/v3` v3.0.6.
3. **adopt (M4):** Use grpc v1.86.0 and protobuf v1.36.12, then `go get golang.org/x/net@latest` (≥ v0.64.0). Set `MaxRecvMsgSize(4096)`. Run `GracefulStop` with a timer that calls `Stop()` at `shutdown_timeout`.
4. **adopt (M5):** Use client_golang v1.25.0 and do not import `promhttp/zstd`. Bump `klauspost/compress` to ≥ v1.20.2 and the `otel` modules to ≥ v1.47.0.
5. **adopt (M6):** Base on `gcr.io/distroless/static-debian13:nonroot`; build with `--platform=$BUILDPLATFORM golang:1.27.5-alpine` and `GOOS`/`GOARCH` from build args, no QEMU.
6. **adopt (M6), needs user decision:** Replace `redis:7.4-alpine` with `redis:8.2-alpine` in compose and integration tests. Pin k6 2.4.0 and Prometheus v3.17.0; run k6 with `--user "$(id -u):$(id -g)"`.
7. **adopt (M7):** Use `ubuntu-26.04`, the section 6 actions pinned by full SHA with a version comment, `gitleaks-action` v3 with `fetch-depth: 0`, and `buf-action` with `setup_only: true`.
8. **adopt (M7):** Add a pinned `govulncheck` step to CI, and `actions/attest` to the release job (`id-token: write`, `attestations: write`, `packages: write`, `contents: read`).
9. **consider:** `encoding/json/v2` for `/v1/check`, to reject duplicate keys. Do not describe the `RateLimit-*` headers as following the IETF draft.
10. **ignore:** `yaml/v4`, rueidis, GoReleaser, `slsa-github-generator` and `setup-qemu-action` for the MVP.
