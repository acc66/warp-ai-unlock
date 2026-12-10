#!/bin/sh
set -eu

mkdir -p /config /state
chown -R 65534:65534 /config

# Shared /state volume coordinates unique IPv4 claims across all 5 containers.
if [ "$(stat -c '%u:%g' /state)" != "65534:65534" ]; then
  chown 65534:65534 /state 2>/dev/null || true
fi
chmod 1777 /state 2>/dev/null || true

exec su-exec 65534:65534 /usr/local/bin/warp-proxy "$@"
