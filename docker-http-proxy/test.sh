#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")"
[[ -f .env ]] || { echo "Missing .env"; exit 1; }
set -a; source .env; set +a

PORTS=(40001 40002 40003 40004 40005 40006 40007 40008 40009 40010)
declare -A seen_ips=()

for port in "${PORTS[@]}"; do
  base="http://127.0.0.1:${port}"
  echo "=== Testing port ${port} ==="

  headers=$(curl --noproxy '' -sS --max-time 10 -x "$base" -D - -o /dev/null http://example.com/ 2>/dev/null || true)
  printf '%s\n' "$headers" | grep -Eq '^HTTP/[0-9.]+ 407' || { echo "FAIL [$port]: missing 407 for unauthenticated request"; exit 1; }

  headers=$(curl --noproxy '' -sS --max-time 10 -x "$base" -U "$PROXY_USER:wrong-password" -D - -o /dev/null http://example.com/ 2>/dev/null || true)
  printf '%s\n' "$headers" | grep -Eq '^HTTP/[0-9.]+ 407' || { echo "FAIL [$port]: wrong password not rejected with 407"; exit 1; }

  trace=$(curl --noproxy '' -fsS --max-time 25 -x "$base" -U "$PROXY_USER:$PROXY_PASS" https://www.cloudflare.com/cdn-cgi/trace)
  warp=$(sed -n 's/^warp=//p' <<<"$trace" | tr -d '\r' | head -1)
  ip=$(sed -n 's/^ip=//p' <<<"$trace" | tr -d '\r' | head -1)
  colo=$(sed -n 's/^colo=//p' <<<"$trace" | tr -d '\r' | head -1)
  loc=$(sed -n 's/^loc=//p' <<<"$trace" | tr -d '\r' | head -1)

  [[ "$warp" == on || "$warp" == plus ]] || { echo "FAIL [$port]: WARP not active (warp=$warp)"; exit 1; }
  [[ "$ip" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || { echo "FAIL [$port]: expected IPv4 exit, got $ip"; exit 1; }

  ipify=$(curl --noproxy '' -fsS --max-time 20 -x "$base" -U "$PROXY_USER:$PROXY_PASS" https://api.ipify.org | tr -d '\r\n')
  [[ "$ipify" == "$ip" ]] || { echo "FAIL [$port]: trace IPv4 ($ip) != ipify IPv4 ($ipify)"; exit 1; }

  curl --noproxy '' -fsS --max-time 20 -x "$base" -U "$PROXY_USER:$PROXY_PASS" http://example.com/ >/dev/null

  if [[ -n "${seen_ips[$ip]:-}" ]]; then
    echo "FAIL [$port]: duplicate IPv4 exit $ip (already used by port ${seen_ips[$ip]})"
    exit 1
  fi
  seen_ips["$ip"]="$port"
  echo "PASS [$port]: auth=407/OK warp=$warp ipv4=$ip colo=$colo loc=$loc http=OK"
done

echo ""
echo "ALL ${#PORTS[@]} PORTS PASSED with ${#PORTS[@]} distinct WARP IPv4 exits:"
for ip in "${!seen_ips[@]}"; do
  printf '  port %s -> %s\n' "${seen_ips[$ip]}" "$ip"
done | sort
