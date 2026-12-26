import http from 'k6/http';
import { check } from 'k6';

http.setResponseCallback(http.expectedStatuses(200, 429));

const TARGET = __ENV.TARGET || 'http://localhost:8081';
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
    http_req_failed: ['rate<0.01'],
    http_req_duration: ['p(99)<10'],
    dropped_iterations: [`count<${maxDropped}`],
  },
};

export default function () {
  const key = `k6-http-${Math.floor(Math.random() * 10000)}`;
  const headers = { 'Content-Type': 'application/json' };
  if (TOKEN) {
    headers.Authorization = `Bearer ${TOKEN}`;
  }
  const res = http.post(
    `${TARGET}/v1/check`,
    JSON.stringify({ policy: 'api-default', key, cost: 1 }),
    { headers }
  );
  check(res, {
    'status is 200 or 429': (r) => r.status === 200 || r.status === 429,
  });
}

export function handleSummary(data) {
  const reqs = data.metrics.http_reqs ? data.metrics.http_reqs.values.count : 0;
  const p99Val = data.metrics.http_req_duration && data.metrics.http_req_duration.values['p(99)'];
  const p99 = p99Val != null ? p99Val.toFixed(2) : 'n/a';
  const failed = data.metrics.http_req_failed ? (data.metrics.http_req_failed.values.rate * 100).toFixed(2) : '0.00';
  return {
    '/loadtest/results/http.json': JSON.stringify(data),
    stdout: `http.js: reqs=${reqs} p99=${p99}ms failed=${failed}%\n`,
  };
}
