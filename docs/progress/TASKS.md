# Progress — ratelimitd

## Handoff
- **Goal:** implement the MVP (M0–M8) from `docs/plans/IMPLEMENTATION_PLAN.md`, one milestone at a time.
- **Workflow:** Claude plans, coordinates, reviews and merges. Antigravity writes all code and unit tests,
  one milestone per delegation, in its own worktree. Claude verifies (`make check`, race tests, gofmt,
  privacy/secret scan, deps vs ADR 0001, owned paths), runs an independent QA review from M1 on, asks the
  user before fast-forwarding and pushing `main`.
- **HOLD (2026-12-17):** portfolio coordinator reserved the Antigravity pool for other projects. Launch no
  Antigravity child until a `GO` message arrives from the portfolio coordinator thread.
- **Last verified state:** M0-M2 on `main` (M2 incl. QA fix-up; review `docs/progress/reviews/m2-redis-backend.md`).
  `make check` and race tests pass; integration tests against redis:7.4-alpine passed (per Antigravity).
- **Next action:** delegate M3 (Config, service, HTTP) to Antigravity. Brief must start with the ponytail
  SKILL.md read instruction (path in `~/.claude/CLAUDE.md`) and require the report to state it was read.
  Include: review R4 (config docs recommend `token_bucket` when `Period_us/Rate` < about 100); server wiring must set
  `ContextTimeoutEnabled: true` on the Redis client (`redisstore.New` rejects clients without it).
- **Blockers:** pool hold only. No CI until M7. M4 tooling is in GOPATH/bin: buf 1.76.0, protoc-gen-go v1.36.12,
  protoc-gen-go-grpc 1.6.2.

## Task board
| Milestone | Status | Branch / notes |
|---|---|---|
| M0 Scaffold (M0.1–M0.2) | done | merged; verified by coordinator |
| M1 Core library | done | merged; review docs/progress/reviews/m1-core-library.md. Fix-up S4 + nits done by a Claude subagent (one-off, Antigravity quota exhausted; user approved) |
| M2 Redis backend | done | merged; review docs/progress/reviews/m2-redis-backend.md |
| M3 Config, service, HTTP | todo | |
| M4 gRPC API | todo | |
| M5 Observability, auth, fail mode | todo | |
| M6 Packaging, load tests | todo | |
| M7 CI and release | todo | |
| M8 Benchmarks, demo, README | todo | |
