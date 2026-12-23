# Progress — ratelimitd

## Handoff
- **Goal:** implement the MVP (M0–M8) from `docs/plans/IMPLEMENTATION_PLAN.md`, one milestone at a time.
- **Workflow:** Claude plans, coordinates, reviews and merges. Antigravity writes all code and unit tests,
  one milestone per delegation, in its own worktree. Claude verifies (`make check`, race tests, gofmt,
  privacy/secret scan, deps vs ADR 0001, owned paths), runs an independent QA review from M1 on, asks the
  user before fast-forwarding and pushing `main`.
- **HOLD (2026-12-17):** portfolio coordinator reserved the Antigravity pool for other projects. Launch no
  Antigravity child until a `GO` message arrives from the portfolio coordinator thread.
- **Last verified state:** M0-M2 on `main`; M3 (Config, service, HTTP, server wiring) implemented on `t3/ratelimitd-m3`.
  `gofmt -l .`, `go vet ./...`, and `go test -race ./...` pass (`golangci-lint` not installed in environment;
  Redis integration tests `-tags integration` unverified here).
- **Next action:** coordinator review of M3, then delegate M4 (gRPC API). `internal/server/server.go` leaves
  `checker`, `ready`, and listener/shutdown seams for wiring gRPC alongside HTTP.
- **Blockers:** pool hold only. No CI until M7. M4 tooling is in GOPATH/bin: buf 1.76.0, protoc-gen-go v1.36.12,
  protoc-gen-go-grpc 1.6.2.

## Task board
| Milestone | Status | Branch / notes |
|---|---|---|
| M0 Scaffold (M0.1–M0.2) | done | merged; verified by coordinator |
| M1 Core library | done | merged; review docs/progress/reviews/m1-core-library.md. Fix-up S4 + nits done by a Claude subagent (one-off, Antigravity quota exhausted; user approved) |
| M2 Redis backend | done | merged; review docs/progress/reviews/m2-redis-backend.md |
| M3 Config, service, HTTP | done | implemented on t3/ratelimitd-m3 (pending coordinator review) |
| M4 gRPC API | in progress | t3/ratelimitd-m4; M4.1 proto and generation done |
| M5 Observability, auth, fail mode | todo | |
| M6 Packaging, load tests | todo | |
| M7 CI and release | todo | |
| M8 Benchmarks, demo, README | todo | |
