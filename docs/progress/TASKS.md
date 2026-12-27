# Progress — ratelimitd

## Handoff
- **Goal:** implement the MVP (M0–M8) from `docs/plans/IMPLEMENTATION_PLAN.md`, one milestone at a time.
- **Workflow:** Claude plans, coordinates, reviews and merges. Antigravity writes all code and unit tests,
  one milestone per delegation, in its own worktree. Claude verifies (`make check`, race tests, gofmt,
  privacy/secret scan, deps vs ADR 0001, owned paths), runs an independent QA review from M1 on, asks the
  user before fast-forwarding and pushing `main`.
- **Last verified state (2026-12-26):** `main` holds M0–M2. M3–M8 are complete on the pushed, stacked branches `t3/ratelimitd-m3`, `-m4`, `-m5` and `-m6-m8` (the last one contains all of them), not merged. CI and release workflows are written but have not run on GitHub: CI runs on `main` and on pull requests only.
- **Redis 8.2 move:** Moved Redis from `7.4-alpine` to `8.2-alpine` (AGPLv3 open-source license option vs RSALv2/SSPLv1 in 7.4).
- **Next action:** Owner's decision on the merge and the first release tag.
- **Blockers:** none recorded. M4 tooling is in GOPATH/bin: buf 1.76.0, protoc-gen-go v1.36.12, protoc-gen-go-grpc 1.6.2.

## Task board
| Milestone | Status | Branch / notes |
|---|---|---|
| M0 Scaffold (M0.1–M0.2) | done | merged; verified by coordinator |
| M1 Core library | done | merged; review docs/progress/reviews/m1-core-library.md. Fix-up S4 + nits done by a Claude subagent (one-off, Antigravity quota exhausted; user approved) |
| M2 Redis backend | done | merged; review docs/progress/reviews/m2-redis-backend.md |
| M3 Config, service, HTTP | done | implemented on t3/ratelimitd-m3 (pending coordinator review) |
| M4 gRPC API | done | t3/ratelimitd-m4; M4.1 and M4.2 complete; commit 2e48903 is M4.1 |
| M5 Observability, auth, fail mode | done | t3/ratelimitd-m5; M5.1–M5.4 and QA review fixes |
| M6 Packaging, load tests | done | t3/ratelimitd-m6-m8 |
| M7 CI and release | files written; the release waits for a tag | t3/ratelimitd-m6-m8; files written, not run on GitHub |
| M8 Benchmarks, demo, README | done | t3/ratelimitd-m6-m8; M8.1 and M8.2 complete |

## M4 re-review follow-ups (closed in M5)
- Stream panic recovery: added; its wiring is covered by `TestStreamRecoverIsWiredThroughServer`.
- Test gaps: `streamDrainDelay=0` and a removed `MaxConnectionIdle` are now caught; keepalive enforcement is
  tested. Removing the keepalive policy entirely is still not caught, because the gRPC default is stricter.
- klauspost/compress CVE: `go.mod` has v1.21.0, above the fixed v1.20.2 (no vulnerability scanner run).

## M5 review follow-ups (open, nits)
- HTTP 401 responses are not in the debug request log (auth wraps logging); they are counted in metrics.
- go-redis prints unstructured pool lines on stderr during an outage, bypassing the JSON logger (NFR-12).
- gRPC calls rejected before the interceptors (over 4 KiB, undecodable protobuf) are not in `request_duration`.
- Streaming RPCs have no auth interceptor. Only exempt streams exist today; a new streaming API would be open.
- A caller deadline shorter than the Redis timeout means a hung backend is not counted for those calls.
