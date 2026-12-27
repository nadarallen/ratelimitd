# Load Tests

k6 load-test scripts for `ratelimitd`, run via `grafana/k6:2.4.0`.

## Scripts

- `k6/http.js`: Constant arrival rate (default `2000` req/s for `30s`) against `POST /v1/check` over 10,000 random keys using policy `api-default`. Proves HTTP throughput and `p(99) < 10ms` with `< 1%` failures and `< 1%` dropped iterations.
- `k6/grpc.js`: Same arrival rate and duration over gRPC (`ratelimitd.v1.RateLimitService/Check`) using `api/proto/ratelimitd/v1/ratelimit.proto`.
- `k6/distributed.js`: Concurrent requests to replicas A (`8081`) and B (`8082`) on a single unique key using policy `loadtest-burst` (limit 50/h). Proves shared Redis state (`allowed_total == 50`, both `allowed_a > 0` and `allowed_b > 0`, and `degraded_total == 0`).

## Running

Start the compose stack first (`docker compose up -d --build`), then run:

```sh
make loadtest
```

## Environment Variables

- `TARGET`: HTTP or gRPC target address (defaults: `http://localhost:8081` for `http.js`, `localhost:9091` for `grpc.js`).
- `TARGET_A`, `TARGET_B`: Replica HTTP URLs for `distributed.js` (defaults: `http://localhost:8081`, `http://localhost:8082`).
- `RATE`: Arrival rate in req/s for `http.js` and `grpc.js` (default: `2000`).
- `DURATION`: Test duration for `http.js` and `grpc.js` (default: `30s`).
- `TOKEN`: Optional Bearer token; `Authorization` header/metadata is sent only when set.

## Results

Summary JSON files are written to `loadtest/results/` (`http.json`, `grpc.json`, `distributed.json`).
