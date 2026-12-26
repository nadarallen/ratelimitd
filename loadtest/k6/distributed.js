import http from 'k6/http';
import { check } from 'k6';
import { Counter } from 'k6/metrics';

http.setResponseCallback(http.expectedStatuses(200, 429));

const TARGET_A = __ENV.TARGET_A || 'http://localhost:8081';
const TARGET_B = __ENV.TARGET_B || 'http://localhost:8082';
const TOKEN = __ENV.TOKEN || '';

const allowedTotal = new Counter('allowed_total');
const allowedA = new Counter('allowed_a');
const allowedB = new Counter('allowed_b');
const degradedTotal = new Counter('degraded_total');

export const options = {
  scenarios: {
    replica_a: {
      executor: 'shared-iterations',
      vus: 10,
      iterations: 200,
      startTime: '0s',
      exec: 'hitA',
    },
    replica_b: {
      executor: 'shared-iterations',
      vus: 10,
      iterations: 200,
      startTime: '0s',
      exec: 'hitB',
    },
  },
  thresholds: {
    allowed_total: ['count<=50', 'count>=50'],
    allowed_a: ['count>0'],
    allowed_b: ['count>0'],
    degraded_total: ['count==0'],
    http_req_failed: ['rate<0.01'],
  },
};

export function setup() {
  return { key: `dist-${Date.now()}-${Math.floor(Math.random() * 1e6)}` };
}

function sendCheck(target, key, replicaCounter) {
  const headers = { 'Content-Type': 'application/json' };
  if (TOKEN) {
    headers.Authorization = `Bearer ${TOKEN}`;
  }
  const res = http.post(
    `${target}/v1/check`,
    JSON.stringify({ policy: 'loadtest-burst', key, cost: 1 }),
    { headers }
  );

  let body = null;
  try {
    body = res.json();
  } catch (_) {
    body = null;
  }

  const isDegraded = body && body.degraded === true;
  if (isDegraded) {
    degradedTotal.add(1);
  }

  check(res, {
    'status is 200 or 429': (r) => r.status === 200 || r.status === 429,
    'not degraded': () => !isDegraded,
  });

  if (body && body.allowed === true) {
    allowedTotal.add(1);
    replicaCounter.add(1);
  }
}

export function hitA(data) {
  sendCheck(TARGET_A, data.key, allowedA);
}

export function hitB(data) {
  sendCheck(TARGET_B, data.key, allowedB);
}

export function handleSummary(data) {
  const total = data.metrics.allowed_total ? data.metrics.allowed_total.values.count : 0;
  const a = data.metrics.allowed_a ? data.metrics.allowed_a.values.count : 0;
  const b = data.metrics.allowed_b ? data.metrics.allowed_b.values.count : 0;
  const degraded = data.metrics.degraded_total ? data.metrics.degraded_total.values.count : 0;
  return {
    '/loadtest/results/distributed.json': JSON.stringify(data),
    stdout: `distributed.js: allowed_total=${total} (a=${a}, b=${b}) degraded=${degraded}\n`,
  };
}
