#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
cd "${ROOT_DIR}"

WAS_RUNNING=0
if [ -n "$(docker compose ps -q)" ]; then
  WAS_RUNNING=1
fi

TMP_DIR="$(mktemp -d)"

cleanup() {
  rm -rf "${TMP_DIR}"
  if [ "${KEEP_RUNNING:-0}" = "1" ]; then
    echo "Prometheus: http://localhost:9095"
  elif [ "${WAS_RUNNING}" = "0" ]; then
    docker compose down -v
  fi
}
trap cleanup EXIT

docker compose up -d --build

# Wait up to 60s for both replicas to report ready.
ready=0
for _ in $(seq 1 60); do
  if curl -fsS "http://127.0.0.1:8081/readyz" >/dev/null 2>&1 && \
     curl -fsS "http://127.0.0.1:8082/readyz" >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 1
done

if [ "${ready}" -ne 1 ]; then
  echo "Replicas did not become ready within 60s" >&2
  exit 1
fi

# Pass API token via curl config file (mode 600) so it never appears in process args.
CURL_CFG="${TMP_DIR}/curl.cfg"
: > "${CURL_CFG}"
chmod 600 "${CURL_CFG}"
if [ -n "${RATELIMITD_API_TOKEN:-}" ]; then
  printf 'header = "Authorization: Bearer %s"\n' "${RATELIMITD_API_TOKEN}" > "${CURL_CFG}"
fi

KEY="demo-$(date +%s)-$$"
PAYLOAD="{\"policy\":\"loadtest-burst\",\"key\":\"${KEY}\",\"cost\":1}"

send_one() {
  local port="$1"
  local out="$2"
  local body_file="${out}.body"
  local code
  code=$(curl -sS --config "${CURL_CFG}" \
    -o "${body_file}" \
    -w "%{http_code}" \
    -H "Content-Type: application/json" \
    -d "${PAYLOAD}" \
    "http://127.0.0.1:${port}/v1/check")
  local degraded=0
  if grep -q '"degraded":true' "${body_file}"; then
    degraded=1
  fi
  local decision="other"
  if grep -q '"allowed":true' "${body_file}"; then
    decision="allowed"
  elif grep -q '"allowed":false' "${body_file}"; then
    decision="denied"
  fi
  printf '%s %s %s\n' "${code}" "${decision}" "${degraded}" > "${out}"
}

for i in $(seq 1 60); do
  send_one 8081 "${TMP_DIR}/a_${i}" &
  send_one 8082 "${TMP_DIR}/b_${i}" &
done
wait

a_allowed=0
a_denied=0
a_other=0
b_allowed=0
b_denied=0
b_other=0
degraded_count=0

for i in $(seq 1 60); do
  read -r code decision deg < "${TMP_DIR}/a_${i}"
  if [ "${code}" != "200" ]; then
    a_other=$((a_other + 1))
  else
    case "${decision}" in
      allowed) a_allowed=$((a_allowed + 1)) ;;
      denied) a_denied=$((a_denied + 1)) ;;
      *) a_other=$((a_other + 1)) ;;
    esac
  fi
  degraded_count=$((degraded_count + deg))

  read -r code decision deg < "${TMP_DIR}/b_${i}"
  if [ "${code}" != "200" ]; then
    b_other=$((b_other + 1))
  else
    case "${decision}" in
      allowed) b_allowed=$((b_allowed + 1)) ;;
      denied) b_denied=$((b_denied + 1)) ;;
      *) b_other=$((b_other + 1)) ;;
    esac
  fi
  degraded_count=$((degraded_count + deg))
done

total_allowed=$((a_allowed + b_allowed))

printf "%-9s %-9s %-9s\n" "Replica" "Allowed" "Denied"
printf "%-9s %-9s %-9s\n" "8081" "${a_allowed}" "${a_denied}"
printf "%-9s %-9s %-9s\n" "8082" "${b_allowed}" "${b_denied}"
printf "Total allowed: %d of 120 (limit 50)\n" "${total_allowed}"

if [ "${total_allowed}" -ne 50 ] || [ $((a_other + b_other)) -ne 0 ] || [ "${degraded_count}" -ne 0 ]; then
  exit 1
fi
