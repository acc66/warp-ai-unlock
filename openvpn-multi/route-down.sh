#!/usr/bin/env bash
set -euo pipefail

# Concurrency-safe OpenVPN policy-based routing teardown hook (route-pre-down).
# Expects OpenVPN env vars: dev, route_vpn_ip, route_table_id.
[[ -n "${dev:-}" && -n "${route_vpn_ip:-}" && -n "${route_table_id:-}" ]] || exit 0

while iptables -w 10 -t nat -D POSTROUTING -s "${route_vpn_ip}/32" -o "${dev}" -j MASQUERADE 2>/dev/null; do :; done
while ip rule del from "${route_vpn_ip}/32" lookup "${route_table_id}" 2>/dev/null; do :; done
ip route del default dev "${dev}" table "${route_table_id}" 2>/dev/null || true
ip addr del "${route_vpn_ip}/32" dev lo 2>/dev/null || true
exit 0
