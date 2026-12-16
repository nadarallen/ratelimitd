# Review: M1 — Core library (branch `t3/implement-m1-core-library`, 8 commits on `main`)

Reviewer: qa-reviewer (independent). Date: 2026-12-16.
Verdict: **approve with fixes** (2 blockers, 5 should-fix, 9 nits). The code is clean, readable and close to the plan.
All named tests exist with the plan's names and values. One fuzz assertion was weakened, but it is documented
under "Open issues". The blockers are small fixes, and both are in the spec, so they must land before M2 ports
the formulas to Lua.

## 1. Verification performed (all run by the reviewer)

| Command | Result |
|---|---|
| `make check` (vet + golangci-lint + `go test -race ./...`) | pass, `0 issues.` |
| `go test -race -count=1 ./...` | 4 packages ok (ratelimittest has no test files) |
| `go test -race -count=5 ./ratelimit/memory/` | ok (1.26 s) |
| `go test -count=1 -v ./ratelimit/...` | 90 `--- PASS`, 0 FAIL/SKIP |
| `make cover` | total **86.2 %** (≥ 80 % ✓); memory 96.9 %; `coverage.out` deleted afterwards |
| `-fuzz FuzzTokenBucketInvariants -fuzztime 10s` | PASS, ~1.14 M execs |
| `-fuzz FuzzGCRAInvariants -fuzztime 10s` | PASS, ~0.94 M execs (weakened invariant, see S2) |
| `-fuzz FuzzSlidingLogInvariants -fuzztime 10s` | PASS, ~0.24 M execs |
| `gofmt -l ratelimit` | clean |
| `git diff main..HEAD -- go.mod go.sum` | no new dependencies |
| privacy grep of `git log -p main..HEAD` (home paths, emails, secrets) | only GitHub noreply author lines |
| `GOARCH=arm64 go build -gcflags=-S ./ratelimit/algo` | **FMADDD at tokenbucket.go:38** (S1) |
| `GOAMD64=v3 go build -gcflags=-S ./ratelimit/algo` | **VFMADD231SD at tokenbucket.go:38** (S1) |
| Probe tests in a scratch copy of the tree (not committed) | reproduce B1, B2, S2, S4, N1, N2, N7 below |

Worktree left clean (`git status` empty).

### Why every test package takes ~1.0 s (question 6)
It is not the tests. `go test -count=1 ./...` without `-race` finishes in 3–18 ms per package, and
`GORACE=atexit_sleep_ms=0 go test -race -count=1 ./...` finishes in 8–55 ms. The second is the race detector's
default `atexit_sleep_ms=1000`: the instrumented binary sleeps 1 s at exit to give racing goroutines a chance to
report. No test uses `time.Sleep`. The only real ticker is the janitor's, at `store.go:98`. The one test that starts
the janitor (`TestMemoryCloseIsIdempotent`) uses a 1-minute interval and closes it immediately, so the ticker never fires.
Optional: export `GORACE=atexit_sleep_ms=0` in the Makefile `test`/`cover` targets to make local runs faster.

## 2. Spec conformance of tests (question 2)

- M1.1–M1.4, M1.7, M1.8: every named test exists, and the asserted values match the plan, for example
  `TestEmissionInterval` 600000/333333/1, `TestGCRAFreshKeyAllowsBurst` RetryAfter 100 ms,
  `TestSlidingLogRetryAfterWithCost` 600 ms, `TestMemoryConcurrentSingleKey` exactly 50 of 200, and the example output `true true false`.
- `FuzzTokenBucketInvariants` and `FuzzSlidingLogInvariants` assert the plan's invariants. TB uses a closed window
  `[t, t+P]`, which is stricter than required. SWL uses the half-open `(t-P, t]`, which is correct.
- `FuzzGCRAInvariants` (`fuzz_test.go:166-174`) is **weakened**. It asserts `<= burst + Period_us/T` over Period
  instead of the plan's `<= burst + rate`. The developer documented this under "Open issues", as AGENTS.md
  requires. It is resolved by S2.
- Gaps (not weakening, just missing): the fuzzers never use `Burst = 0`, never move the clock backwards, cap
  Period at 60 s, and never check that `RetryAfter` is sufficient. See N5.

## 3. Findings

### BLOCKER

#### B1 — Validated limits overflow `time.Duration` (negative `ResetAfter`); huge bursts break float TB and the Lua port
- **Where:** `ratelimit/limit.go:83-86` (the guard `EffectiveBurst() > MaxInt64/2/EmissionInterval()`), plus
  `tokenbucket.go:63-64` and `gcra.go:62-63` (`time.Duration(us) * time.Microsecond`).
- **Problem:** The guard only keeps `B·T` in µs below `MaxInt64/2`. `Decision` durations are nanoseconds, so
  any `B·T > ~9.22e15 µs` (292 years) wraps. The plan's M1.1 edge case says "integer overflow is impossible within
  validated ranges".
- **Evidence (probe):** `Limit{GCRA or TokenBucket, Rate: 1, Period: MaxPeriod, Burst: 300}` passes `Validate()`.
  Draining it gives `ResetAfter = -2496095h34m33.7s` (ns = -8985944073709551616) for **both** algorithms.
- **Same root cause:** the TB `float64` state loses integer precision above 2^53. Probe:
  `Limit{TokenBucket, Rate: 1e9, Period: 1ms, Burst: 1<<60}` is valid, but a cost-1 request returns
  `Remaining == capacity` and `Tokens` unchanged, so **the bucket never drains**. In the M2 Lua port (Lua 5.1 numbers are
  doubles), GCRA `tat + T·cost` and `floor(diff/T)` also become inexact once values exceed 2^53 µs. With today's
  `now ≈ 1.8e15 µs`, the current guard lets `B·T` reach 4.6e18.
- **Fix:** replace the guard with one bound that holds in Go ns durations, float64 and Lua doubles:
  `const MaxResetMicros = 1 << 52 // ≈142 years` and, for TB and GCRA,
  `if B > MaxResetMicros / T { return ErrInvalidLimit }`.
  This bound gives `B ≤ 2^52`, so TB tokens stay exact. TB `ResetAfter ≤ B·Period/Rate < B·(T+1) ≤ 2^53 µs < 292 y`.
  GCRA `now + B·T < 2^53`. Record the bound in ARCHITECTURE §3/§4 next to `MaxPeriod`.
- **Failing test to add** (`limit_test.go`, `TestLimitValidate` rows, wantErr):
  `{GCRA, Rate 1, Period MaxPeriod, Burst 300}` and `{TokenBucket, Rate 1_000_000_000, Period 1ms, Burst 1<<60}`.
  Add an algo test that drains `{GCRA, Rate 1, Period MaxPeriod, Burst 142}` and asserts `ResetAfter > 0`.

#### B2 — Token bucket credits the same time twice when the clock goes backwards then forwards (bypass under replica clock skew)
- **Where:** `ratelimit/algo/tokenbucket.go:37-39` (`last = nowUs` even when `nowUs < last`). The code follows
  ARCHITECTURE §4.1 literally (`last = now`), so the spec is wrong.
- **Problem:** A backwards step sets `last` into the past. The next forward request counts the same interval again.
  In Redis mode `now` comes from each replica's wall clock (§4). Two replicas skewed by Δ that alternate requests gain
  `Δ·r` free tokens per pair. This breaks NFR-02 ("two replicas never jointly allow more than the limit"). GCRA does
  not have this problem, because it uses `tat = max(stored, now)`.
- **Evidence (probe):** rate 10/s, burst 5. Drain at t=1 s, then a request at t=0.5 s (denied), then a request
  at t=1 s with cost 5 → **allowed (full burst with zero net elapsed time)**. GCRA on the same schedule → denied.
  `TestTokenBucketClockGoesBackwards` only checks the single backwards step, so it misses this.
- **Fix:** `elapsed = max(0, now - last); tokens = min(B, tokens + elapsed*r); last = max(last, now)`. Amend §4.1
  in the same change so the Lua port (M2.2) inherits it. TTL stays correct because it is relative to the caller's
  `now`.
- **Failing test** (extend `TestTokenBucketClockGoesBackwards`):
  ```go
  s, _, _ := TokenBucket(nil, 1_000_000, lim, 5)        // drained
  s, _, _ = TokenBucket(&s, 500_000, lim, 1)            // clock back 500ms
  s, dec, _ := TokenBucket(&s, 1_000_000, lim, 1)       // back to t=1s
  if dec.Allowed || s.Tokens != 0 { t.Fatal("token gain from clock skew") }
  ```

### SHOULD-FIX

#### S1 — Go may fuse `tokens + elapsed*r` into an FMA, breaking the "bit-for-bit with Lua" contract
- **Where:** `ratelimit/algo/tokenbucket.go:38`.
- **Evidence:** compiler output has `FMADDD` (GOARCH=arm64) and `VFMADD231SD` (GOAMD64=v3) on that line. The Go
  spec allows fusing `x*y + z`. Redis Lua computes the product and sum with separate roundings, so arm64 builds
  (Graviton, Apple Silicon) can differ from Lua in the last ulp. That flips `tokens >= cost`, `floor` or `ceil`
  at boundaries and breaks FR-08 conformance. CI on amd64 v1 would not catch it.
- **Fix:** force rounding of the product with an explicit conversion, which the spec says prevents fusion:
  `tokens = min(b, tokens+float64(float64(elapsed)*r))`, with a comment. Check the other float expressions
  (`(costF-tokens)/r`, `(b-tokens)/r`). They have no multiply-add, so they are fine. Add a short note to §4.1.
- **Test:** none possible in portable unit tests. Add a CI step on arm64 (or `GOAMD64=v3`) that runs
  `TestGCRAEquivalentToTokenBucket` and the conformance suite, or grep the `-S` output in `make check`.

#### S2 — Open issue: GCRA `T = floor(Period_us/Rate)` allows more than `burst+rate` per Period (or far less when `Rate > Period_us`)
- **Where:** `ratelimit/limit.go:119-128` (`EmissionInterval`) and `gcra.go:21`. The test is weakened at `fuzz_test.go:166-174`.
- **Evidence (probe):** `GCRA 1500/2ms, burst 1` allows **2000** in 2 ms (+33 %). `GCRA 10000/1ms, burst 1`
  allows **1000** in 1 ms (−90 %; T is clamped to 1), while TB with the same limit allows ~10000. The overshoot
  factor is at most `(T+1)/T`. It is negligible for normal configurations (T ≥ 1000 µs → < 0.1 %) but real for
  very high rates.
- **Severity:** medium. It does not affect typical limits, but it breaks the `Limit` contract ("at most Rate per
  Period") and FR-03, and M2 freezes whatever is chosen into Lua.
- **Recommended resolution (one option):** **use the ceiling and add one validation rule.**
  1. `T = ceil(Period_us / Rate)`, computed as `(p + r - 1) / r` in Go. In Lua use `math.ceil(p / r)`, which is exact
     because `p ≤ 3.2e13 < 2^53`. GCRA then never exceeds `burst + rate` in any Period, the limiter errs on the
     safe side, and the plan's original fuzz invariant can be restored unchanged.
  2. For GCRA, `Validate` rejects `Rate > Period_us` (more than 1 unit per µs) with `ErrInvalidLimit`. This removes
     the silent 10× under-allow from clamping T to 1. Users who need such rates should use `token_bucket`.
  3. Document in §4.2 that GCRA rounds the rate down to `1/T` (relative error < 1/T). TB keeps the exact rate.
     The equivalence property is only claimed for divisible periods, so it is unaffected.
  - Plan impact: `TestEmissionInterval` "3/1s" changes from 333333 to **333334**, and the "1000000/1ms → 1" row
    stays (EmissionInterval still clamps; Validate rejects it for GCRA). This needs coordinator approval because it
    edits a plan-specified value.
  - Alternatives considered: (a) accept floor and document it. This is cheapest, but the limiter then exceeds its
    configured rate. (b) Require `Period_us % Rate == 0`. This rejects common limits such as 3/s.
    (c) Scaled-integer GCRA. This overflows int64 at `now·Rate`.
- **Failing test (after the decision):** restore `maxWindowCost(allowed, periodUs, true) <= burst+rate` in
  `FuzzGCRAInvariants`, with seed `f.Add(uint32(1500), uint32(10), uint32(2), …)`, which is already in the corpus.

#### S3 — `memory.Options` zero value means "no key cap, no janitor", contrary to §5.1 defaults (unbounded memory)
- **Where:** `ratelimit/memory/store.go:31-36`, `75-78` and `87-91`.
- **Problem:** §5.1 says `MaxKeys` defaults to 1 000 000 and `SweepInterval` defaults to 1 m, but it also says
  `0 = unlimited` and `0 disables`. Those two statements contradict each other for a Go zero value. The
  implementation chose "0 = off", so `memory.New(memory.Options{})` has no cap and no janitor. Probe:
  `maxKeys=0 janitor=false`. With attacker-chosen keys (client IP or user ID), that is unbounded growth and violates
  NFR-05 unless M3 config always sets both.
- **Fix (needs a decision):** either (a) 0 → default and negative → disabled/unlimited, updating §5.1 and the doc
  comments, or (b) keep the current semantics, change §5.1 to say so, and make the M3 config layer apply
  1 000 000 / 1 m. Option (a) is safer by default.
- **Failing test (for a):** `s := New(Options{}); if s.maxKeys != 1_000_000 || s.stopCh == nil { t.Fatal(...) }`.

#### S4 — Sliding log copies and allocates the whole log on every call (NFR-04)
- **Where:** `ratelimit/algo/slidinglog.go:30-31` (copy after prune) and `:45` (second copy on allow).
- **Evidence:** benchmark with rate 10 000, 9 000 live entries: **25 µs/op, 147 KB/op, 2 allocs/op**. NFR-04 targets
  in-memory `Allow` p99 < 5 µs. For comparison, GCRA through the store measures 229 ns/op.
- **Fix:** prune by reslicing (`pruned := state.Entries[idx:]`, no copy). On deny, return the reslice. Reading
  without writing does not corrupt the input, so the plan's aliasing rule still holds. On allow with
  `now >= last entry` (the common case), `append(pruned, now…)`. On the rare backwards-clock insert, allocate.
  Update `TestSlidingLogDenyDoesNotMutate`. Its "mutating returned slice must not affect input" check
  (`slidinglog_test.go:159-163`) goes beyond the plan, which only forbids corrupting the input. Drop that check or
  document the ownership transfer.
- **Test:** add `BenchmarkSlidingLogRate10000` with `b.ReportAllocs()` and target ≤ 1 alloc/op amortised.

#### S5 — Token bucket `RetryAfter` is sometimes 1 µs short (float rounding)
- **Where:** `ratelimit/algo/tokenbucket.go:48`.
- **Evidence:** in 200 000 random (rate ≤ 10 000, period ≤ 60 s, burst ≤ 100) cases, there was **1** case where
  retrying after exactly `RetryAfter` is denied again: `rate=2 period=9.022s burst=26 cost=16 retry=1m11.88421s`.
  Clients honouring `Retry-After` get a second 429.
- **Fix:** after the ceil, `if tokens + float64(float64(retry)*r) < costF { retry++ }`, using the same non-fused form
  as S1. Do the same in Lua. Apply the same check to `ResetAfter`.
- **Failing test:** `TestTokenBucketRetryAfterIsSufficient`, seeded loop as above, asserting that the request
  succeeds at `now + RetryAfter`.

### NIT

- **N1** `slidinglog.go:75` — `TTL = Period+1ms` can be shorter than `ResetAfter` when entries are in the future
  (backwards clock or skewed Redis replicas). Probe: `ResetAfter=2s`, `ttl=1.001s`, so the state is evicted early
  and up to Rate extra requests get through. Fix: `ttl = max(periodUs, resetAfterUs) + ttlGraceUs`.
- **N2** `memory/store.go:272-283` — `hashLimit` hashes the raw `Burst`, so `Burst:0` and `Burst:Rate` (the same
  limit) reset state. Probe: a second full drain was allowed. Hash `EffectiveBurst()` instead. Put the function
  where M2 can reuse it (for example `ratelimit.LimitHash`) so `{lh}` matches between backends.
- **N3** `slidinglog_test.go:112` calls `SlidingLog` with `cost 0`, which violates the function's precondition,
  only to reach the empty-log branch. The `if cost > 0` guard at `slidinglog.go:44` exists only for that call. Assert
  empty-log `ResetAfter == 0` through a public path, or drop the guard and the call.
- **N4** Doc drift (AGENTS.md: update docs when deviating). The exported `MaxPeriod` and the overflow rule are not in
  ARCHITECTURE §3. §5.3 still shows `Run(t, newLimiter)` without `Options`. The `Options.MaxKeys` comment ("<= 0
  unlimited") contradicts §5.1 (see S3).
- **N5** Fuzz coverage: add `Burst = 0` (rawBurst modulo 10 001 including 0), negative advances (clock skew;
  this would have caught B2), `Period` up to `MaxPeriod`, and "allowed at now+RetryAfter" (S5).
- **N6** `ratelimit/ratelimittest/scenarios.go:205-216` `expired_key_is_fresh`: algorithmic pruning alone produces the same
  result, so the scenario cannot detect a broken TTL. By design, TTL ≥ ResetAfter makes expiry observationally
  invisible. For M2, assert key absence directly with miniredis (`mr.Exists`) after FastForward. Also add a
  `invalid_limit` → `ErrInvalidLimit` scenario. Otherwise the suite is backend-agnostic: it uses a fixed `t0`, a
  fresh limiter per scenario, no map iteration, and `AdvanceHook` mirrors every positive advance. Durations
  are exact.
- **N7** `TestValidateCost` covers only TB. Add a SWL row where capacity = Rate even when Burst = 0.
- **N8** `store.go:96-108` — the janitor's `ticker.C` branch is never exercised (runJanitor 85.7 %). This is acceptable
  under the real-ticker spec. If wanted, inject the tick channel through an unexported field for a test.
- **N9** `store.go:159` allocates a new `*entry` per `Allow` (2 allocs/op). Mutate the existing entry in place.
  It is a micro-optimisation, and the store is well under the NFR-04 budget.

## 4. Memory store concurrency review (question 3) — no defects found
- Per-shard `sync.Mutex` held across load → algo → store. `-race -count=5` is clean. Single key: exactly 50 of 200.
  64 keys × 50: exactly burst per key.
- Expired entries are deleted on read with a `keyCount` decrement before the slot is re-reserved. A policy or
  algorithm change resets state but keeps the slot. Type assertions are safe because the algorithm and hash both
  match before reuse.
- `MaxKeys`: the CAS loop never over-admits. At capacity it sweeps only the inserting shard (per §5.1), so a full
  store can reject a key even when other shards hold expired entries. That is spec behaviour; document it. A
  full-shard scan under lock on every insert at capacity is O(MaxKeys/Shards). It is fine at the defaults but worth
  noting for an adversarial key flood.
- `Close`: idempotent via `sync.Once`, waits for the janitor (`doneCh`), so no goroutine leak. `Allow` re-checks
  `closed` under the shard lock and returns `ErrBackend`. The janitor uses the injected clock for expiry and a real
  ticker for cadence (per spec).

## 5. Summary of required actions before merge
1. B1: replace the overflow guard with `B·T ≤ 2^52 µs`, and amend §3/§4.
2. B2: `last = max(last, now)` in TB, amend §4.1, extend the clock-backwards test.
3. Decide S2 (recommended: ceil plus `Rate ≤ Period_us` for GCRA) and S3 before M2 starts, then apply S1, S4 and S5.

## Re-check of fix-up (a6b9144..62352bc)

Reviewer: qa-reviewer (independent re-check). Date: 2026-12-16. Branch `t3/m1-core-review-fixes`, 7 commits.
Verdict: **approve, OK to merge**. Every blocker and should-fix is fixed as the user decided. There are no new blockers.
Two small doc mismatches (R1, R2) should be fixed before the M2 Lua port is written from the docs. They take a few
minutes and can go in a follow-up commit or the M2 brief.

### Verification (run by the reviewer)
| Command | Result |
|---|---|
| `make check` | pass, golangci-lint `0 issues.`, all packages ok |
| `GORACE=atexit_sleep_ms=0 go test -race -count=1 ./...` | 4 packages ok (10–113 ms) |
| `go test -race -count=5 ./ratelimit/memory/` | ok (1.19 s) |
| `go test -count=1 -v ./ratelimit/...` | 104 `--- PASS`, 0 FAIL/SKIP |
| `-fuzz` 15 s each: TokenBucket / GCRA / SlidingLog `*Invariants` | PASS, 1.85 M / 1.48 M / 0.91 M execs |
| `make cover` | total **88.1 %** (ratelimit 100, algo 99.0, memory 96.3); `coverage.out` deleted |
| `GOARCH=arm64` and `GOAMD64=v3 go build -gcflags=-S ./ratelimit/algo`, grep FMA | **no FMADD/VFMADD** (S1 fixed) |
| `go test -bench BenchmarkSlidingLogFull -benchmem` | allowed 41 ns/op, 0 allocs; denied 29 ns/op, 0 allocs (was 25 µs, 147 KB) |
| `git diff a6b9144..HEAD -- go.mod go.sum` | empty |
| changed paths | only `ratelimit/**`, `Makefile`, `docs/ARCHITECTURE.md`, `docs/plans/IMPLEMENTATION_PLAN.md` |
| privacy grep of `git log -p a6b9144..HEAD` | no home paths, emails or secrets; author is the GitHub noreply address |
| `time.Sleep` in `*_test.go` | none |
| M1.1–M1.8 boxes in the plan | still `[x]` |
| `gofmt -l ratelimit`; `git status` after the runs | clean; worktree clean |

Probe tests ran in a scratch copy of HEAD and were not committed:
- **B2 original probe:** drain at 1 s, request at 0.5 s, then cost 5 at 1 s → **denied**. A further probe alternates two replicas skewed by −200 ms for 100 rounds over about 99 ms: 0 allowed, so there is no skew gain.
- **S2 original probe:** `GCRA 10000/1ms` is now rejected by `Validate`. I sent one request every µs for 5 Periods with `GCRA 1500/2ms b1`, `700/1ms b1`, `3/1s b1` and `999/1ms b7`. The most any closed Period window allowed was 1001, 501, 3 and 507, all at or below burst+rate.
- **B1:** the 300-burst and `1<<60` limits are now invalid. At the edges the code works: TB burst 2^52 at T=1 drains exactly, and so do GCRA `1/365d` burst 142 and TB `7/365d` at maximum burst. `ResetAfter` stays positive.
- **S5, wider than the dev's test:** 1 M cases with rate ≤ 1e6, period ≤ 1 h, burst ≤ 1e6 and `now ≈ 1.7e15` gave **0** retries denied at `now+RetryAfter`. In 19 cases `RetryAfter` was 1 µs longer than needed, which errs on the safe side. The `ceilWaitUs` loop ran 0 extra iterations in 2 M cases at maximum-burst limits, so it ends quickly.
- **S4:** 20 rounds of 200 goroutines on one sliding-log key, with a concurrent `Sweep`, under `-race -count=3`: exactly 50 allowed per round and no race. Deny never changes the input. On allow, the input's elements within its length stay intact. Reusing an old state after an allow does overwrite the newer state's appended slot (probe: `a=[100 200 300 500]`). That is the documented ownership transfer, and the memory store never does it: it loads, runs and stores under the shard lock and drops the old entry.

### Original findings
- **B1:** verified fixed. `limit.go` uses `B > MaxResetMicros/T` → `ErrInvalidLimit`, with `MaxResetMicros = 1<<52`. Documented in §3, §4 and plan M1.1. Tests cover both probe limits plus drain tests for TB and GCRA.
- **B2:** verified fixed. `last = max(last, now)` in `tokenbucket.go:41` and in §4.1. `TestTokenBucketClockGoesBackwards` was extended with the probe sequence.
- **S2:** verified fixed. `EmissionInterval` returns `ceil(p/Rate)` (min 1). For GCRA, `Validate` rejects `Rate > Period_µs`. The strict invariant `capacity+rate` is back in `FuzzGCRAInvariants`, and the 1500/2ms seed is still there. `TestEmissionInterval` 3/1s now gives 333334, and the plan and §4/§4.2 match. The Open issue is marked resolved. See R4 for one consequence.
- **S3:** verified fixed. Zero values give 1,000,000 keys, a 1 m sweep and 64 shards. Negative values mean unlimited or disabled. §5.1 and the plan's edge cases match. `TestMemoryDefaultOptions` was added. The example closes the store, so the janitor goroutine does not leak.
- **S1:** verified fixed. The code uses `tokens+float64(float64(elapsed)*r)` and the assembly has no FMA. The order (product, then sum) is the same as Lua. Documented in the §4.1 notes.
- **S5:** verified fixed. `ceilWaitUs` is applied to both `RetryAfter` and `ResetAfter`, with a seeded 200 k regression test and a RetryAfter-sufficiency check in all three fuzzers.
- **S4:** verified fixed. Pruning reslices, and the common allow path appends in place. Only a backwards-clock insert allocates. The ownership transfer is documented in the `SlidingLog` doc comment. There is no data race (see the probe above).
- **N1:** verified fixed in code (`ttl = max(Period, ResetAfter)+1ms`, plus a test). The doc was **not** updated: see R1.
- **N2:** verified fixed. `hashLimit` uses `EffectiveBurst()`, with a test. The hash is not yet shared with M2, and §5.2 still says `Burst`: see R2.
- **N3:** verified fixed. The cost-0 call and the `if cost > 0` guard were removed.
- **N4:** verified fixed. §3 now has `MaxPeriod` and `MaxResetMicros`, §5.3 has the `Run(t, f, opts)` signature, and the `Options` comments match §5.1.
- **N5 (partial):** deferred-ok. The fuzzers now cover Burst 0 and RetryAfter sufficiency. They still have no negative advances and cap Period at 60 s. B2 now has a deterministic test, so this can wait. Add skewed advances before the M2 conformance work.
- **N6:** deferred-ok. Asserting key absence with miniredis (`mr.Exists`) belongs to M2. Add the `invalid_limit` scenario then.
- **N7:** verified fixed. Added SWL rows: cost 10 passes and cost 11 fails.
- **N8:** deferred-ok. The real ticker is what the spec asks for; this is only a coverage gap.
- **N9:** deferred-ok. It is a micro-optimisation, and the store is well within the NFR-04 budget.

### New issues
- **R1 (SHOULD-FIX, doc only):** `docs/ARCHITECTURE.md` §4.3 still says `TTL = Period (+1 ms)`. The code (`ratelimit/algo/slidinglog.go:78`) uses `max(Period, ResetAfter) + 1 ms`. M2.2 ports the Lua from §4.3, so the Redis sliding log would bring back N1: early eviction when entries are in the future because of replica skew. Fix: update the §4.3 TTL line.
- **R2 (SHOULD-FIX, doc only):** `docs/ARCHITECTURE.md:194` says `{lh}` hashes `(Rate, Period, Burst)`. The memory store hashes `EffectiveBurst()`. Change the line to `EffectiveBurst` so the Redis keys behave the same: `Burst 0` and `Burst == Rate` must not reset state. Optionally export the hash for reuse, as N2 suggested.
- **R3 (NIT, doc only):** the §4.1 note says "increment by 1 µs **if** …". The code loops (`for … us++`). The probe never needed more than one step, but the Lua port should match the code exactly. Change it to "while".
- **R4 (NIT, informational, follows from the user's S2 choice):** the ceiling rounds the GCRA rate down by up to `1/T`. When T is small this is a large cut. `GCRA 999/1ms` gets T=2 and allows about 500 per ms (−50 %), and `1500/2ms` allows about 1000 (−33 %). It errs on the safe side, and §4.2 states the bound correctly. Suggestion: in the M3 config docs, recommend `token_bucket` when `Period_µs/Rate` is under about 100.
- **R5 (NIT):** `FuzzTokenBucketInvariants` now limits `rate ≤ Period_µs` (`ratelimit/algo/fuzz_test.go:79`), copied from the GCRA fuzzer. TB still accepts such limits, so the fuzzers no longer cover TB's T=1 high-rate path. The unit tests and my S5 probe do cover it, and found no failures. Drop the cap for TB.
- **R6 (NIT, behaviour note):** after a backwards clock step, TB keeps `last` in the future. `RetryAfter`, `ResetAfter` and the TTL are measured from `last`, not from `now`. Probe: drained at 1 s, then a request at 0.5 s gets `RetryAfter=100ms` and TTL 501 ms, and a retry at 0.6 s is still denied. GCRA reports 600 ms. This is not a bypass. In Redis, TTL is relative to real time; in the memory store, eviction after a lasting backwards step follows real elapsed time. If you want GCRA-like behaviour, add `max(0, last-now)` to the waits. Optional; record it in §4.1 either way.

### Summary
All decisions are implemented exactly as the user chose (B1, B2, S2, S3), and S1, S4 and S5 are fixed. Merge. Before
briefing M2, fix R1 and R2 (two doc lines), and preferably R3 too.
