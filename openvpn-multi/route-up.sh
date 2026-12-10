#!/usr/bin/env bash
set -euo pipefail

# Concurrency-safe OpenVPN policy-based routing hook (route-up).
# Expects OpenVPN env vars: dev, route_vpn_ip, route_table_id.
[[ -n "${dev:-}" && -n "${route_vpn_ip:-}" && -n "${route_table_id:-}" ]] || exit 0

ip addr replace "${route_vpn_ip}/32" dev lo

while ip rule del from "${route_vpn_ip}/32" lookup "${route_table_id}" 2>/dev/null; do :; done
ip route replace default dev "${dev}" table "${route_table_id}"
ip rule add from "${route_vpn_ip}/32" lookup "${route_table_id}"

while iptables -w 10 -t nat -D POSTROUTING -s "${route_vpn_ip}/32" -o "${dev}" -j MASQUERADE 2>/dev/null; do :; done
iptables -w 10 -t nat -A POSTROUTING -s "${route_vpn_ip}/32" -o "${dev}" -j MASQUERADE
exit 0
