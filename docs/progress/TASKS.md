# Progress — ratelimitd

## Handoff
- **Goal:** implement the MVP (M0–M8) from `docs/plans/IMPLEMENTATION_PLAN.md`, one milestone at a time.
- **Workflow:** Claude plans, coordinates, reviews and merges. Antigravity writes all code and unit tests,
  one milestone per delegation, in its own worktree. Claude verifies (`make check`, race tests, gofmt,
  privacy/secret scan, deps vs ADR 0001, owned paths), runs an independent QA review from M1 on, asks the
  user before fast-forwarding and pushing `main`.
- **HOLD (2026-12-17):** portfolio coordinator reserved the Antigravity pool for other projects. Launch no
  Antigravity child until a `GO` message arrives from the portfolio coordinator thread.
- **Last verified state:** M0–M3 complete; M4.1 and M4.2 complete on `t3/ratelimitd-m4`. M4 proto lint/generation,
  generated-code drift check, `gofmt -l .`, `go vet ./...`, and `go test -race -count=1 -p 2 ./...` pass.
  `golangci-lint run ./...` was attempted but blocked by the non-interactive runner's permission gate.
  Redis integration tests (`-tags integration`) remain unverified.
- **Next action:** M4 is complete; stop here for coordinator review. M5 has not been started.
- **Blockers:** pool hold only. No CI until M7. M4 tooling is in GOPATH/bin: buf 1.76.0, protoc-gen-go v1.36.12,
  protoc-gen-go-grpc 1.6.2.

## Task board
| Milestone | Status | Branch / notes |
|---|---|---|
| M0 Scaffold (M0.1–M0.2) | done | merged; verified by coordinator |
| M1 Core library | done | merged; review docs/progress/reviews/m1-core-library.md. Fix-up S4 + nits done by a Claude subagent (one-off, Antigravity quota exhausted; user approved) |
| M2 Redis backend | done | merged; review docs/progress/reviews/m2-redis-backend.md |
| M3 Config, service, HTTP | done | implemented on t3/ratelimitd-m3 (pending coordinator review) |
| M4 gRPC API | done | t3/ratelimitd-m4; M4.1 and M4.2 complete; commit 2e48903 is M4.1 |
| M5 Observability, auth, fail mode | todo | |
| M6 Packaging, load tests | todo | |
| M7 CI and release | todo | |
| M8 Benchmarks, demo, README | todo | |

## M4 re-review follow-ups (accepted, for M5 or later)
- Streaming RPCs (health Watch, reflection) have no panic recovery; add a stream recovery interceptor in M5 with the auth work.
- Test gaps: streamDrainDelay=0 and a removed MaxConnectionIdle are not caught; keepalive enforcement is untested.
- Fix the klauspost/compress CVE in M5.
