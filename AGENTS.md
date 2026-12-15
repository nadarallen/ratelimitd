# AGENTS.md — instructions for coding agents

This repository is **ratelimitd**, a Go rate-limiting library and service. The design is done; your job
is to implement it, milestone by milestone, exactly as planned.

## Read first, in this order
1. `docs/plans/IMPLEMENTATION_PLAN.md`: the ordered milestones, tasks and checklist. This is your work queue.
2. `docs/ARCHITECTURE.md`: components, interfaces, algorithms, API contracts, data model, error handling, security.
3. `docs/REQUIREMENTS.md`: requirement IDs (`FR-*`, `NFR-*`). Tasks reference them.
4. `docs/decisions/`: accepted decisions. Do not reverse one silently; if you believe a decision is wrong,
   stop and write the problem down in the plan's "Open issues" section instead of working around it.

## How to work
- Work **one milestone at a time, in order**, and tasks in the order listed. Do not start milestone N+1
  while any task in milestone N is unticked, unless the plan says the tasks are independent.
- Keep the directory layout, package names, exported names and function signatures from the plan and the
  architecture doc. If you must deviate, update both documents in the same change and say why.
- **Every change ships with unit tests.** Implement the named tests in each task (same names, same
  assertions) plus any extra ones you need. Use table-driven tests, the fake clock in `clock/`, and
  `miniredis` for Redis unit tests. Real-Redis tests use testcontainers behind the `integration` build tag.
- Never use `time.Sleep` in unit tests to wait for time to pass. Advance the fake clock.
- Before ticking a task, run **its acceptance command** and make sure it passes. Before ticking a
  milestone, also run the full check: `make check` (once it exists; until then `go vet ./... && go test -race ./...`).
- Tick the checkbox (`- [x]`) for the task in `docs/plans/IMPLEMENTATION_PLAN.md` in the same change
  that completes it. Keep the plan's checklist truthful: never tick a task whose acceptance command fails.
- Keep commits small and focused, one task per commit where practical, using Conventional Commit
  messages (`feat(redis): add GCRA Lua script`).
- Format with `gofmt`/`goimports`, keep `go vet` and `golangci-lint` clean.
- Do not add dependencies beyond those listed in `docs/decisions/0001-stack-and-architecture.md`
  without recording why in that ADR (append a short "Amendment" section).

## Hard rules
- **No secrets** in the repository: no passwords, tokens or keys in code, config, tests or docs. Secrets
  come from environment variables (`RATELIMITD_REDIS_PASSWORD`, `RATELIMITD_API_TOKEN`). `.env` files are
  gitignored; commit only `.env.example` with placeholder values.
- **No personal or machine-specific paths** (home directories, usernames, local IPs) in any file.
- **Free tiers only.** Every dependency must be free and open source. Hosting, CI and registries must be
  free for public repositories and must not require a credit card.
- Do not log rate-limit keys or request bodies at `info` level; keys can contain user IDs or IPs.
- Do not commit generated binaries, coverage files or load-test output.

## Commands
| Purpose | Command |
|---|---|
| Download deps | `go mod download` |
| Unit tests | `go test -race ./...` |
| Integration tests (needs Docker) | `go test -race -tags integration ./...` |
| Lint | `golangci-lint run` |
| Regenerate protobuf | `make proto` |
| Full local check | `make check` |
| Run locally | `go run ./cmd/ratelimitd -config configs/ratelimitd.example.yaml` |
| Run stack | `docker compose up --build` |
