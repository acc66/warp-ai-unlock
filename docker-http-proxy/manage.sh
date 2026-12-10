#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")"
[[ -f .env ]] || { echo "Missing .env"; exit 1; }
set -a; source .env; set +a

PORTS=(40001 40002 40003 40004 40005 40006 40007 40008 40009 40010)
SLOT_RE='^([1-9]|10)$'

is_ipv4() {
  [[ "$1" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]]
}

slot_bind_ip() {
  local port="$1" slot admin_port health bind_ip
  slot=$((port - 40000))
  admin_port=$((41000 + slot))
  health=$(curl --noproxy '' -fsS --max-time 3 "http://127.0.0.1:${admin_port}/healthz" 2>/dev/null || true)
  bind_ip=$(sed -n 's/.*"bind_ip":"\([^"]*\)".*/\1/p' <<<"$health" | head -1)
  printf '%s' "${bind_ip:-default}"
}

check_port() {
  local port="$1" trace ip loc colo warp ipify bind_ip
  trace=$(curl --noproxy '' -fsS --max-time 20 -x "http://127.0.0.1:$port" -U "$PROXY_USER:$PROXY_PASS" \
    https://www.cloudflare.com/cdn-cgi/trace 2>/dev/null) || {
      printf '%s\tFAIL\t-\t-\t-\t-\t-\n' "$port"
      return
    }
  ip=$(sed -n 's/^ip=//p' <<<"$trace" | tr -d '\r' | head -1)
  loc=$(sed -n 's/^loc=//p' <<<"$trace" | tr -d '\r' | head -1)
  colo=$(sed -n 's/^colo=//p' <<<"$trace" | tr -d '\r' | head -1)
  warp=$(sed -n 's/^warp=//p' <<<"$trace" | tr -d '\r' | head -1)
  bind_ip=$(slot_bind_ip "$port")

  if [[ "$warp" != on && "$warp" != plus ]]; then
    printf '%s\tNOT_WARP\t%s\t%s\t%s\t-\t%s\n' "$port" "${ip:--}" "${colo:--}" "${loc:--}" "$bind_ip"
    return
  fi
  if ! is_ipv4 "$ip"; then
    printf '%s\tNOT_IPV4\t%s\t%s\t%s\t-\t%s\n' "$port" "${ip:--}" "${colo:--}" "${loc:--}" "$bind_ip"
    return
  fi
  ipify=$(curl --noproxy '' -fsS --max-time 15 -x "http://127.0.0.1:$port" -U "$PROXY_USER:$PROXY_PASS" \
    https://api.ipify.org 2>/dev/null | tr -d '\r\n' || true)
  printf '%s\tOK\t%s\t%s\t%s\t%s\t%s\n' "$port" "$ip" "${colo:--}" "${loc:--}" "${ipify:--}" "$bind_ip"
}

run_check() {
  local quiet="${1:-0}"
  local tmpdir seen=' ' ok_count=0 dup_count=0 fail_count=0
  tmpdir=$(mktemp -d)
  for port in "${PORTS[@]}"; do
    check_port "$port" > "$tmpdir/$port" &
  done
  wait

  local output=""
  output+=$'PORT\tSTATUS\tEXIT_IPV4\tCOLO\tREGION\tIPIFY_V4\tBIND_IP\tDUPLICATE\n'
  for port in "${PORTS[@]}"; do
    local line p status ip colo loc ipify bind_ip duplicate=NO
    line=$(cat "$tmpdir/$port")
    IFS=$'\t' read -r p status ip colo loc ipify bind_ip <<< "$line"
    if [[ "$status" == OK ]]; then
      if [[ "$seen" == *" $ip "* ]]; then
        duplicate=YES
        dup_count=$((dup_count + 1))
      else
        seen+="$ip "
        ok_count=$((ok_count + 1))
      fi
    else
      fail_count=$((fail_count + 1))
    fi
    output+=$(printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$p" "$status" "$ip" "$colo" "$loc" "$ipify" "$bind_ip" "$duplicate")$'\n'
  done
  rm -rf "$tmpdir"

  if [[ "$quiet" != "1" ]]; then
    printf '%s' "$output"
  fi
  [[ "$ok_count" -eq ${#PORTS[@]} && "$dup_count" -eq 0 && "$fail_count" -eq 0 ]]
}

rotate_slot() {
  local n="$1" extra_avoid="${2:-}" rounds="${3:-40}"
  local args=(-rotate -rounds "$rounds")
  if [[ -n "$extra_avoid" ]]; then
    args+=(-avoid "$extra_avoid")
  fi
  docker compose exec -T "warp-proxy-$n" /usr/local/bin/warp-proxy "${args[@]}"
}

current_slot_ip() {
  local port="$1" line p status ip rest
  line=$(check_port "$port")
  IFS=$'\t' read -r p status ip rest <<< "$line"
  if [[ "$status" == OK ]]; then
    printf '%s' "$ip"
  fi
}

case "${1:-help}" in
  check|ips)
    run_check 0
    ;;
  wait)
    timeout_sec="${2:-120}"
    deadline=$((SECONDS + timeout_sec))
    while (( SECONDS < deadline )); do
      if run_check 1; then
        run_check 0
        exit 0
      fi
      sleep 3
    done
    run_check 0 || true
    exit 1
    ;;
  list)
    host="${2:-}"
    [[ -n "$host" ]] || { echo 'Usage: bash manage.sh list PUBLIC_IP'; exit 1; }
    for port in "${PORTS[@]}"; do
      printf '%s:%s@%s:%s\n' "$PROXY_USER" "$PROXY_PASS" "$host" "$port"
    done
    echo 'WARNING: output contains proxy password' >&2
    ;;
  export)
    host="${2:-}"
    out="${3:-/root/warp-http-proxies.txt}"
    [[ -n "$host" ]] || { echo 'Usage: bash manage.sh export PUBLIC_IP [OUTPUT_TXT]'; exit 1; }
    umask 077
    : > "$out"
    for port in "${PORTS[@]}"; do
      printf '%s:%s@%s:%s\n' "$PROXY_USER" "$PROXY_PASS" "$host" "$port" >> "$out"
    done
    chmod 600 "$out"
    echo "Exported ${#PORTS[@]} proxies to $out"
    ;;
  status)
    docker compose ps
    ;;
  logs)
    if [[ -n "${2:-}" ]]; then
      n="$2"
      [[ "$n" =~ $SLOT_RE ]] || { echo 'Slot must be 1-10'; exit 2; }
      docker compose logs --tail=100 "warp-proxy-$n"
    else
      docker compose logs --tail=20
    fi
    ;;
  restart)
    if [[ -n "${2:-}" ]]; then
      n="$2"
      [[ "$n" =~ $SLOT_RE ]] || { echo 'Slot must be 1-10'; exit 2; }
      docker compose restart "warp-proxy-$n"
    else
      docker compose restart
    fi
    ;;
  rotate)
    target="${2:-all}"
    if [[ "$target" == all ]]; then
      old_ips=()
      for port in "${PORTS[@]}"; do
        ip=$(current_slot_ip "$port")
        [[ -n "$ip" ]] && old_ips+=("$ip")
      done
      all_old_csv=$(IFS=,; echo "${old_ips[*]}")
      for port in "${PORTS[@]}"; do
        n=$((port - 40000))
        if [[ -n "$all_old_csv" ]] && rotate_slot "$n" "$all_old_csv" 15 2>/dev/null; then
          continue
        fi
        rotate_slot "$n" "" 40
      done
      run_check 0
    else
      [[ "$target" =~ $SLOT_RE ]] || { echo 'Usage: bash manage.sh rotate [1-10|all]'; exit 2; }
      rotate_slot "$target" "" 40
      run_check 0
    fi
    ;;
  start)
    docker compose build warp-proxy-1
    docker compose up -d --remove-orphans
    ;;
  stop)
    docker compose stop
    ;;
  test)
    bash test.sh
    ;;
  *)
    echo 'Usage: bash manage.sh {start|stop|status|check|ips|wait [SEC]|list PUBLIC_IP|export PUBLIC_IP [FILE]|logs [N]|restart [N]|rotate [N|all]|test}'
    ;;
esac
