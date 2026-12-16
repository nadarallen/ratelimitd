# M2 Redis backend: review

Scope: `git diff main..HEAD` (branch `t3/m2-redis-backend`), checked against ARCHITECTURE §4–§5 and §9 and plan M2.
The developer had already run `make check`, the race tests, coverage and the privacy grep, so this review did not repeat them.

**Verdict: approve with fixes.** Fix M-1 and M-2 before merge. The rest can be follow-ups.

## Method
I wrote throwaway probes, since deleted. They ran a random schedule of 400 steps per limit against both the memory store and the Redis store and compared each decision exactly.
- The schedule mixed same-instant steps, microsecond steps, steps of up to one Period, and backwards clock steps, both small and up to Period/2.
- The costs were 1, the full capacity, and random values.
- It covered 11 extreme limits:
  - Token bucket with `Rate = 2^62+12345` and `Burst = 1`.
  - Token bucket and GCRA at `B*T ≈ MaxResetMicros` with Period set to `MaxPeriod`, to 7 ms with Rate 3, and to 1 ms with T = 1.
  - GCRA with `Rate = 999983` per 365 days.
  - Sliding log at `MaxSlidingWindowRate` and `MaxPeriod`, with cost up to 10000 (the batched ZADD), and with Rate 13 per 1 ms.
- It ran against both miniredis and real `redis:7.4-alpine` (testcontainers).

Results:
- Token bucket: all 5 limits match bit for bit, including the backwards-clock steps.
- Sliding log: both limits match, including the backwards-clock steps.
- GCRA: 2 of the 4 limits diverge. See M-1.

## Findings

### M-1 (major): GCRA Lua loses integer precision when `now + 2·B·T > 2^53`, so RetryAfter is 1 µs off from Go
`ratelimit/redisstore/scripts/gcra.lua:27-30`: `new_tat = tat + increment` is evaluated before subtracting `burst_offset`.
- Once the bucket is drained, `tat ≈ now + B·T`, and the denied path adds `T·cost` with `cost` up to `B`. The intermediate value can therefore reach `now + 2·B·T`.
- With `now ≈ 1.77e15` and `B·T` above about 3.6e15 µs (any valid limit with `B·T` in (3.6e15, 2^52]), the value exceeds 2^53. The double rounds, and `retry_after_us = -diff` differs from Go's int64 result.
- So the claim in ARCHITECTURE §4 that "B*T <= 2^52 keeps doubles exact" does not hold here.

Reproduction (real Redis and miniredis give the same result): `Limit{GCRA, Rate:1, Period:MaxPeriod, Burst:142}`. At a fixed `now`, send cost 142 (allowed), then cost 142 again:
- memory: `RetryAfter = 1154807h14m8.75283s`
- redis: `RetryAfter = 1154807h14m8.752829s`

`Limit{GCRA, Rate:1000, Period:1ms, Burst:2^52}` reproduces it the same way with cost `2^52`.
- Fix (Lua; mirror the order in Go for symmetry): `local diff = (now_us - tat) + (burst_offset - increment)`. Then `allowed` is `diff >= 0`, and `new_tat = tat + increment` is computed only on the allowed path, where it is at most `now + B·T`.
  - Every intermediate value then stays within ±(B·T + backwards skew).
  - Alternative: tighten `MaxResetMicros` to 2^51. That also requires changing the documents.
- Proposed failing test: add a `TestRedisMatchesMemoryExtremeLimits` row for each of the two limits above. Send `cost = B` twice at the same instant and assert `redis == memory`.

### M-2 (major): `Options.Timeout` does nothing unless the caller sets `ContextTimeoutEnabled`
`ratelimit/redisstore/store.go:142`: `context.WithTimeout(ctx, s.timeout)` is ignored for socket reads by go-redis v9 clients created with default options.
- Probe: a TCP listener that never answers, `Timeout: 20ms`, and `redis.Options{MaxRetries:-1}`. `Allow` took **5.003 s** and then failed with an i/o timeout.
- With `ContextTimeoutEnabled: true`, it took 20.9 ms.
- ARCHITECTURE §9 and plan M2.1 (`TestTimeout`: "Timeout 20ms → ErrBackend within 200 ms") treat the Timeout option alone as enough. The test passes only because it sets the flag (`store_test.go:217`).
- Any library user, or M3 if it forgets, gets 3–5 s stalls instead of a fast fail-open.
- Fix: in `New`, inspect `Options()` on `*redis.Client`, `*redis.ClusterClient` or `*redis.Ring`, and return an error (or force the documented requirement) when `ContextTimeoutEnabled` is false. Also record the requirement in ARCHITECTURE §5.2.
- Proposed failing test: `TestTimeoutWithoutContextFlag`. Use the same proxy without `ContextTimeoutEnabled` and expect either that `New` errors or that `Allow` takes no more than 200 ms.

### m-1 (minor): the equivalence test does not cover the limits or clock behaviour where the backends can diverge
`store_test.go:268` `TestRedisMatchesMemory` uses one small limit per algorithm (7 per 100 ms), with no backwards clock steps and no large values. That is why it missed M-1.
- Add the extreme limits from the Method section and negative steps. The probe design above runs in about 2 s on miniredis.

### m-2 (minor): the token-bucket TTL is measured from `now`, but the newly added §4.1 note says "TTL measured from last"
`algo/tokenbucket.go`, `memory/store.go:173` and `tokenbucket.lua` (`PEXPIRE` relative to the write) all expire the key at `now + ResetAfter + 1 ms`. The bucket is full only at `last + ResetAfter`.
- After a backwards step of Δ > 1 ms, the key expires up to Δ early. The next request then gets a fresh, full bucket and is over-granted up to `Δ·r` tokens.
- Example: TB burst 5 at 10/s, drained at t=0. The clock steps back to -300 ms and a denied request rewrites the TTL to 501 ms. At t=250 ms there are 5 tokens instead of 2.5.
- Both backends behave the same way, so this is a mismatch between the documents and the code, not a divergence between backends.
- Either set the TTL to `ResetAfter + (last - now) + 1 ms` in both backends, or reword the §4.1 note.

### m-3 (minor): the memory and Redis stores diverge when a key alternates between limits
The memory store holds one entry per `key` and resets it when the limit hash changes. Redis keeps a separate key for each `{alg, lh}`.
- With A, then B, then A on the same key within the TTL, the memory store starts A fresh while Redis resumes A's old state.
- The only conformance scenario is A→B, so it passes.
- Real impact is low (config reload or a mixed-version rollout), but it breaks the "memory and Redis are proven equivalent" claim. Document it, or add a scenario that pins the intended behaviour.

### n-1 (nit): `TestIntegrationConformance` neither skips nor really exercises `expired_key_is_fresh`
Plan M2.4 says to skip it. It passes on real Redis without TTL elapsing only because expired state and refilled state give the same decision. Harmless, but the test name overstates what it checks.

### n-2 (nit): `New` uses the 50 ms default Timeout for the dial plus three sequential `SCRIPT LOAD` calls
Over TLS or across regions this can fail startup spuriously. Consider giving `New` a separate, larger load timeout.

## Checked and found correct
- **GCRA emission interval:** the Lua `math.ceil(p/rate)` equals Go's integer `(p+r-1)/r` for all `p ≤ MaxPeriod`, because the division is correctly rounded and `p < 2^53`.
- **`floor` versus integer division:** the remaining-count computations match because their operands are non-negative.
- **Token-bucket storage:** `%.17g` round-trips the stored tokens exactly.
- **Token-bucket arithmetic:** Lua's separate MUL/ADD opcodes rule out fused multiply-add, so results match Go.
- **Return values:** they are integers and at most 2^52, so Redis's integer truncation of Lua numbers is lossless.
- **Sliding log:** score round-trips through RESP2 script replies and `tonumber` are exact. The `(now-P, now]` prune boundary and the k-th entry retry calculation match Go. Batched ZADD at cost 10000 works on real Redis.
- **Redis 7.4 number formatting:** it converts Lua number arguments with `double2ll`, so `PEXPIRE` never receives scientific notation.
- **Error mapping:** Redis, network, context and closed-store errors all wrap `ErrBackend`, and pre-cancelled context handling matches the memory store.
- **`NOSCRIPT`:** the fallback works; `TestIntegrationNoScriptRecovery` passes.
