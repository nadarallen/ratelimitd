# Progress — ratelimitd

## Handoff
- **Goal:** implement the MVP (M0–M8) from `docs/plans/IMPLEMENTATION_PLAN.md`, one milestone at a time.
- **Workflow:** Claude plans, coordinates, reviews and merges. Antigravity writes all code and unit tests,
  one milestone per delegation, in its own worktree. Claude verifies (`make check`, race tests, gofmt,
  privacy/secret scan, deps vs ADR 0001, owned paths), runs an independent QA review from M1 on, asks the
  user before fast-forwarding and pushing `main`.
- **HOLD (2026-12-16):** Antigravity five-hour quota at 0% (resets 2026-12-16T13:14:13Z; weekly 41% left,
  resets 2026-12-22T06:19:49Z). Do not delegate before the reset.
- **Last verified state:** M1 on `main`. M2 is implemented on local branch `t3/m2-redis-backend` (`478e9cc`),
  **not merged**: `make check` and race tests pass (redisstore coverage 83.7%), go.mod tidied, but QA found two
  major bugs. Integration tests passed per Antigravity and were not re-run by the coordinator.
- **Next action:** M2 fix-up delegation to Antigravity (new worktree; start with
  `git reset --hard t3/m2-redis-backend && git rebase main`). Findings: `docs/progress/reviews/m2-redis-backend.md`
  on that branch. Fix M-1 (GCRA precision on deny), M-2 (decided: `New` returns an error when a `*redis.Client`,
  `ClusterClient` or `Ring` lacks `ContextTimeoutEnabled`; document in ARCHITECTURE §5.2), m-1 (extreme limits and
  backwards clock in `TestRedisMatchesMemory`), m-2 (reword the §4.1 TTL note), m-3 (document), n-1, n-2.
  Then verify, re-check, fast-forward, push, remove the worktrees/branches. Then M3 (note review R4 in config docs).
- **Blockers:** quota only. Antigravity reported the `ponytail` skill is not present in its environment; check
  `agy plugin` before relying on it. No CI until M7. Tooling for M4 is in GOPATH/bin: buf 1.76.0,
  protoc-gen-go v1.36.12, protoc-gen-go-grpc 1.6.2.

## Task board
| Milestone | Status | Branch / notes |
|---|---|---|
| M0 Scaffold (M0.1–M0.2) | done | merged; verified by coordinator |
| M1 Core library | done | merged; review docs/progress/reviews/m1-core-library.md. Fix-up S4 + nits done by a Claude subagent (one-off, Antigravity quota exhausted; user approved) |
| M2 Redis backend | in review (HOLD) | `t3/m2-redis-backend`; fix-up pending, unmerged |
| M3 Config, service, HTTP | todo | |
| M4 gRPC API | todo | |
| M5 Observability, auth, fail mode | todo | |
| M6 Packaging, load tests | todo | |
| M7 CI and release | todo | |
| M8 Benchmarks, demo, README | todo | |
