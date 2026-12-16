# Progress — ratelimitd

## Handoff
- **Goal:** implement the MVP (M0–M8) from `docs/plans/IMPLEMENTATION_PLAN.md`, one milestone at a time.
- **Workflow:** Claude plans, coordinates, reviews and merges. Antigravity writes all code and unit tests,
  one milestone per delegation, in its own worktree. Claude verifies (`make check`, race tests, gofmt,
  privacy/secret scan, deps vs ADR 0001, owned paths), runs an independent QA review from M1 on, asks the
  user before fast-forwarding and pushing `main`.
- **Last verified state:** `main` = planning docs only; no code yet.
- **Next action:** M0 delegated to Antigravity; verify its branch when it reports.
- **Blockers:** none.

## Task board
| Milestone | Status | Branch / notes |
|---|---|---|
| M0 Scaffold (M0.1–M0.2) | in progress | Antigravity worktree |
| M1 Core library | todo | |
| M2 Redis backend | todo | |
| M3 Config, service, HTTP | todo | |
| M4 gRPC API | todo | |
| M5 Observability, auth, fail mode | todo | |
| M6 Packaging, load tests | todo | |
| M7 CI and release | todo | |
| M8 Benchmarks, demo, README | todo | |
