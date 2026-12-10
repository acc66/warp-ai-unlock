#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR=$(cd "$(dirname "$0")/.." && pwd)
SCRIPT="${ROOT_DIR}/openvpn-multi/openvpn-multi.sh"

bash -n "$SCRIPT"
bash -n "${ROOT_DIR}/openvpn-multi/route-up.sh"
bash -n "${ROOT_DIR}/openvpn-multi/route-down.sh"

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

RAW_DIR="$TMP/raw"
OVPN_DIR="$TMP/etc_openvpn"
mkdir -p "$RAW_DIR" "$OVPN_DIR"

printf 'demo-user\ndemo-pass\n' > "$TMP/pass.txt"

cat > "$RAW_DIR/jp_tokyo.ovpn" <<'EOF'
dev tun
remote 198.51.100.10 1194 udp
auth-user-pass
<ca>
OLD-CA-BLOCK
</ca>
EOF

cat > "$RAW_DIR/us_west.ovpn" <<'EOF'
dev tun
remote 198.51.100.20 1194 udp
auth-user-pass
<ca>
OLD-CA-BLOCK
</ca>
EOF

echo "Testing import..."
OVPN_DIR="$OVPN_DIR" bash "$SCRIPT" import "$RAW_DIR" "$TMP/pass.txt"
grep -q '^dev tun0$' "$OVPN_DIR/jp_tokyo.conf"
grep -q '^setenv route_vpn_ip 10.163.0.100$' "$OVPN_DIR/jp_tokyo.conf"
grep -q '^setenv route_table_id 100$' "$OVPN_DIR/jp_tokyo.conf"
grep -q '^route-nopull$' "$OVPN_DIR/jp_tokyo.conf"
grep -q '^dev tun1$' "$OVPN_DIR/us_west.conf"
grep -q '^setenv route_vpn_ip 10.163.0.101$' "$OVPN_DIR/us_west.conf"

echo "Testing check-conflicts (clean)..."
OVPN_DIR="$OVPN_DIR" bash "$SCRIPT" check-conflicts

echo "Testing check-conflicts (--fix on duplicate tun)..."
cp "$OVPN_DIR/us_west.conf" "$OVPN_DIR/zz_dup_test.conf"
if OVPN_DIR="$OVPN_DIR" bash "$SCRIPT" check-conflicts >/dev/null 2>&1; then
  echo "FAIL: expected conflict detection"
  exit 1
fi
OVPN_DIR="$OVPN_DIR" bash "$SCRIPT" check-conflicts --fix
grep -q '^dev tun2$' "$OVPN_DIR/zz_dup_test.conf"
grep -q '^setenv route_vpn_ip 10.163.0.102$' "$OVPN_DIR/zz_dup_test.conf"
grep -q '^setenv route_table_id 102$' "$OVPN_DIR/zz_dup_test.conf"
OVPN_DIR="$OVPN_DIR" bash "$SCRIPT" check-conflicts

echo "Testing update-ca..."
cat > "$TMP/new_ca.ovpn" <<'EOF'
<ca>
NEW-CA-BLOCK-2026
</ca>
EOF
# Run update-ca with mocked systemctl no-op so we don't touch host openvpn services
mkdir -p "$TMP/bin"
cat > "$TMP/bin/systemctl" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
chmod +x "$TMP/bin/systemctl"
PATH="$TMP/bin:$PATH" OVPN_DIR="$OVPN_DIR" bash "$SCRIPT" update-ca "$TMP/new_ca.ovpn"
grep -q 'NEW-CA-BLOCK-2026' "$OVPN_DIR/jp_tokyo.conf"
grep -q 'NEW-CA-BLOCK-2026' "$OVPN_DIR/us_west.conf"

echo "Testing backup..."
OVPN_DIR="$OVPN_DIR" bash "$SCRIPT" backup "$TMP/bundle.tar.gz"
[[ -f "$TMP/bundle.tar.gz" ]]
tar -tzf "$TMP/bundle.tar.gz" | grep -q '^jp_tokyo.conf$'
tar -tzf "$TMP/bundle.tar.gz" | grep -q '^pass.txt$'

echo "PASS: all openvpn-multi regression tests passed"
