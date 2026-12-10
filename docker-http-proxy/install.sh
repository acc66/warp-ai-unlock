#!/usr/bin/env bash
set -euo pipefail

[[ ${EUID} -eq 0 ]] || { echo 'Run as root'; exit 1; }
for cmd in docker git curl openssl; do
  command -v "$cmd" >/dev/null || { echo "Missing $cmd"; exit 1; }
done
docker compose version >/dev/null || { echo 'Docker Compose v2 required'; exit 1; }

SCRIPT_DIR=""
if [[ -n "${BASH_SOURCE[0]:-}" && -f "${BASH_SOURCE[0]}" ]]; then
  SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
fi

if [[ -n "$SCRIPT_DIR" && -f "$SCRIPT_DIR/compose.yaml" && -f "$SCRIPT_DIR/proxy.go" ]]; then
  WORK_DIR="$SCRIPT_DIR"
else
  dest="${INSTALL_DIR:-/opt/warp-http-proxy}"
  if [[ ! -d "$dest/.git" ]]; then
    git clone https://github.com/acc66/warp-ai-unlock.git "$dest"
  elif [[ "${SKIP_GIT_PULL:-0}" != "1" ]]; then
    git -C "$dest" pull --ff-only
  fi
  WORK_DIR="$dest/docker-http-proxy"
fi

cd "$WORK_DIR"

if [[ ! -f .env ]]; then
  umask 077
  u="${PROXY_USER:-}"
  p="${PROXY_PASS:-}"
  if [[ -z "$u" ]]; then
    read -rp 'Proxy username [warpuser]: ' u </dev/tty
    u=${u:-warpuser}
  fi
  if [[ -z "$p" ]]; then
    read -rsp 'Proxy password (blank = random): ' p </dev/tty
    echo
    [[ -n "$p" ]] || p=$(openssl rand -hex 20)
  fi
  [[ "$u" =~ ^[a-zA-Z0-9_-]+$ && "$p" =~ ^[a-zA-Z0-9_-]+$ ]] || { echo 'Use letters, digits, _ and -'; exit 1; }
  cat > .env <<EOF
PROXY_USER=$u
PROXY_PASS=$p
BIND_IP=${BIND_IP:-0.0.0.0}
IP_MODE=${IP_MODE:-ipv4}
PROBE_BATCH_SIZE=${PROBE_BATCH_SIZE:-6}
WARP_BIND_IPS=${WARP_BIND_IPS:-}
EOF
elif [[ -n "${WARP_BIND_IPS:-}" ]] && ! grep -q '^WARP_BIND_IPS=' .env; then
  printf '\nWARP_BIND_IPS=%s\n' "$WARP_BIND_IPS" >> .env
fi
chmod 600 .env

docker compose config -q

# Remove legacy single-instance and 10-container WARP proxy containers while keeping existing WARP config volumes.
legacy_containers=(
  docker-http-proxy-http-proxy-1
  docker-http-proxy-warp-1
  docker-http-proxy-http-proxy-1-1 docker-http-proxy-warp-1-1
  docker-http-proxy-http-proxy-2-1 docker-http-proxy-warp-2-1
  docker-http-proxy-http-proxy-3-1 docker-http-proxy-warp-3-1
  docker-http-proxy-http-proxy-4-1 docker-http-proxy-warp-4-1
  docker-http-proxy-http-proxy-5-1 docker-http-proxy-warp-5-1
)
docker rm -f "${legacy_containers[@]}" 2>/dev/null || true

# Build the shared image once, then launch all 10 isolated instances (slightly staggered for smooth fresh WARP registration).
docker compose build warp-proxy-1
docker compose up -d --remove-orphans warp-proxy-1 warp-proxy-2 warp-proxy-3 warp-proxy-4 warp-proxy-5
for i in 6 7 8 9 10; do
  docker compose up -d "warp-proxy-$i"
  sleep 1.5
done

echo "Waiting for all 10 instances to acquire distinct WARP IPv4 exits..."
if bash manage.sh wait "${WAIT_TIMEOUT:-120}"; then
  echo "Installed 10 WARP HTTP proxies on ports 40001-40010 with 10 distinct IPv4 exits."
else
  echo "WARNING: Not all 10 unique IPv4 exits were ready within timeout. Inspect with: bash manage.sh status && bash manage.sh logs" >&2
  exit 1
fi
echo "Manage: cd $WORK_DIR && bash manage.sh check"
echo "Rotate: cd $WORK_DIR && bash manage.sh rotate"
echo "List:   cd $WORK_DIR && bash manage.sh list YOUR_PUBLIC_IP"
echo "Export: cd $WORK_DIR && bash manage.sh export YOUR_PUBLIC_IP /root/warp-http-proxies.txt"
echo "Restrict inbound TCP ports 40001-40010 to trusted client IPs."
