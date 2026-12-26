# M4 re-review: gRPC API fixes

Branch `t3/ratelimitd-m4`, de7c403..87a847b. Reviewed 2026-12-23 against `m4.md`.

**Verdict: PASS WITH NITS.** All 4 majors and all minors are fixed or settled by a recorded decision. No new blocker or major.

## Original findings
| # | Finding | Result |
|---|---|---|
| 1 | Handler panic kills the process | Fixed (`grpcapi/recover.go`, chained before auth). Log has the method only. |
| 2 | Invalid UTF-8 returns `Internal` | Accepted by decision; documented in §7.2 and pinned on the wire. |
| 3 | Watch/reflection hold shutdown | Fixed for idle and busy streams (`server/drain.go`). One residual case, nit A. |
| 4 | Health and drain untested | Fixed. Mutations for all five original gaps are now killed. |
| 5 | Forced gRPC stop silent | Fixed: logged and returned as `DeadlineExceeded`. |
| 6 | Backend closed under handlers | Fixed: bounded 500 ms join, backend left open if a handler is stuck. |
| 7 | Missing gRPC limits | Fixed: 250 streams, 1 MiB headers, 5 min idle, 10 s minimum ping. |
| 8 | Untested mapping and fields | Fixed: every field compared, fail-open and `Internal` cases added. |
| 9 | `DeadlineExceeded` mapping unreachable | Removed; §7.2 explains the code. |

Nits from the first review (command comment, fail-open versus readiness) are fixed.

## Nits (none blocks merge)
A. `internal/server/drain.go:36` and `docs/ARCHITECTURE.md` §9 ("cannot hold it"): a stream client that stops
reading blocks the handler in `SendMsg`, which uses the transport context, not the cancelled wrapper context.
Reproduced: a reflection client that sends without receiving made `Run` wait the full `shutdown_timeout` (1 s in
the probe) and return `DeadlineExceeded` (process exit 1). The forced stop still bounds it, below the grace period.
Fix: soften the doc sentence. Failing test if the guarantee is wanted:

```go
func TestShutdownNotHeldByStalledReader(t *testing.T) {
	_, conn, cancel, done := startServer(t, panicLimiter{}, nil, nil, nil, time.Second)
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	s, err := reflectionpb.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for s.Send(&reflectionpb.ServerReflectionRequest{
			MessageRequest: &reflectionpb.ServerReflectionRequest_FileContainingSymbol{
				FileContainingSymbol: "ratelimitd.v1.RateLimitService"}}) == nil {
		}
	}()
	time.Sleep(500 * time.Millisecond) // probe only: let the send window fill
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
```

B. `internal/server/server.go:159`: only unary calls have panic recovery. The streaming handlers are all library
code (health `Watch`, reflection), so the risk is low. Add a stream recover interceptor before any application
stream; note that `drainingStream.RecvMsg` receives on its own goroutine, which such an interceptor cannot cover.
Not run: no streaming panic was injected.

C. Test gaps (mutations survived): `streamDrainDelay` set to 0 (`server.go:265`), so delivery of `NOT_SERVING`
before the stream ends is not reliably pinned; removing `MaxConnectionIdle` (`server.go:154`). The keepalive
enforcement policy was not mutated and has no test.

D. Draining ends `Watch` with `Canceled` ("Stream has ended.", from grpc-go) and reflection with `Unavailable`.
Clients should treat both as reconnect.

## Verification run (87a847b)
- `go test -race -count=1 -p 2 -cover ./...`: all 10 packages with tests ok. Coverage: grpcapi 57.7, server 86.0,
  httpapi 92.9, service 95.2 (%). grpcapi is lower than before (73.7); the recovery interceptor is tested from
  `internal/server`.
- `go test -race -count=10 -p 2 ./internal/server/ ./internal/grpcapi/`: ok, no flakes.
- `go vet`, `gofmt -l .`: clean. `golangci-lint run`: 0 issues.
- `quality.sh .`: format, lint, test, build, secrets, sast PASS; **deps FAIL** (klauspost/compress CVE-2026-116591,
  scheduled for M5 by decision).
- Scratch-copy probe: 30 shutdowns with 20 reflection streams plus a `Watch`, at varying offsets, repeated 3 times
  under `-race`: no race, no error; shutdown about 103 ms in the logged runs.
- 12 mutations in a scratch copy: 10 killed (removing `UnaryRecover` crashes the test binary), 2 survived (nit C).
- Not run: `-tags integration`, govulncheck, `buf lint` and proto drift (no proto change in this range).
