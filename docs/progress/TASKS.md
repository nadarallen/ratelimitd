# Progress — ratelimitd

## Handoff
- **Goal:** implement the MVP (M0–M8) from `docs/plans/IMPLEMENTATION_PLAN.md`, one milestone at a time.
- **Workflow:** Claude plans, coordinates, reviews and merges. Antigravity writes all code and unit tests,
  one milestone per delegation, in its own worktree. Claude verifies (`make check`, race tests, gofmt,
  privacy/secret scan, deps vs ADR 0001, owned paths), runs an independent QA review from M1 on, asks the
  user before fast-forwarding and pushing `main`.
- **Last verified state:** M1 merged to `main` (types, token bucket, GCRA, sliding log, fuzz tests, conformance suite, memory store) after QA review + fix-up + re-check; `make check`, race tests, fuzzing pass; coverage 88.1%.
- **Next action:** delegate M2 (Redis backend) to Antigravity. Include in the M2 brief: review follow-ups R4–R6 and deferred nits N5 (backwards-clock fuzzing), N6 (miniredis key-absence checks, `invalid_limit` scenario); store TB tokens with %.17g; Lua must follow ARCHITECTURE §4 exactly (ceil T, last=max(last,now), retry `while` loop, TTL formulas, `{lh}` over EffectiveBurst).
- **Blockers:** none. Tooling for M4 installed in GOPATH/bin: buf 1.76.0, protoc-gen-go v1.36.12, protoc-gen-go-grpc 1.6.2.

## Task board
| Milestone | Status | Branch / notes |
|---|---|---|
| M0 Scaffold (M0.1–M0.2) | done | merged; verified by coordinator |
| M1 Core library | done | merged; review docs/progress/reviews/m1-core-library.md. Fix-up S4 + nits done by a Claude subagent (one-off, Antigravity quota exhausted; user approved) |
| M2 Redis backend | todo | |
| M3 Config, service, HTTP | todo | |
| M4 gRPC API | todo | |
| M5 Observability, auth, fail mode | todo | |
| M6 Packaging, load tests | todo | |
| M7 CI and release | todo | |
| M8 Benchmarks, demo, README | todo | |
