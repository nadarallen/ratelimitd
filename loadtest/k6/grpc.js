import grpc from 'k6/net/grpc';
import { check } from 'k6';

const TARGET = __ENV.TARGET || 'localhost:9091';
const RATE = parseInt(__ENV.RATE || '2000', 10);
const DURATION = __ENV.DURATION || '30s';
const TOKEN = __ENV.TOKEN || '';

function parseDurationSeconds(d) {
  const m = /^(\d+)(ms|s|m|h)$/.exec(d.trim());
  if (!m) return 30;
  const n = parseInt(m[1], 10);
  switch (m[2]) {
    case 'ms': return Math.max(1, Math.ceil(n / 1000));
    case 's': return n;
    case 'm': return n * 60;
    case 'h': return n * 3600;
    default: return 30;
  }
}

const maxDropped = Math.max(1, Math.floor(RATE * parseDurationSeconds(DURATION) * 0.01));

const client = new grpc.Client();
client.load(['/proto'], 'ratelimitd/v1/ratelimit.proto');
let connected = false;

export const options = {
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  scenarios: {
    constant_rate: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: 200,
      maxVUs: 1000,
    },
  },
  thresholds: {
    checks: ['rate>0.99'],
    grpc_req_duration: ['p(99)<10'],
    dropped_iterations: [`count<${maxDropped}`],
  },
};

export default function () {
  if (!connected) {
    client.connect(TARGET, { plaintext: true });
    connected = true;
  }

  const key = `k6-grpc-${Math.floor(Math.random() * 10000)}`;
  const params = TOKEN ? { metadata: { authorization: `Bearer ${TOKEN}` } } : {};
  const res = client.invoke(
    'ratelimitd.v1.RateLimitService/Check',
    { policy: 'api-default', key, cost: 1 },
    params
  );

  check(res, {
    'status is OK': (r) => r && r.status === grpc.StatusOK,
    // proto3 JSON omits false values, so allowed may be undefined when false.
    'allowed is boolean': (r) =>
      r && r.message && (typeof r.message.allowed === 'boolean' || r.message.allowed === undefined),
  });
}

export function handleSummary(data) {
  const reqs = data.metrics.iterations ? data.metrics.iterations.values.count : 0;
  const p99Val = data.metrics.grpc_req_duration && data.metrics.grpc_req_duration.values['p(99)'];
  const p99 = p99Val != null ? p99Val.toFixed(2) : 'n/a';
  return {
    '/loadtest/results/grpc.json': JSON.stringify(data),
    stdout: `grpc.js: reqs=${reqs} p99=${p99}ms\n`,
  };
}
