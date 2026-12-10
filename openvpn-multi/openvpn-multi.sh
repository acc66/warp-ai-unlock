#!/usr/bin/env bash
# Multi-country OpenVPN + Policy-Based Routing (10.163.0.1xx -> tunX) one-click deploy & server migration tool.
# Usage:
#   bash openvpn-multi.sh backup [OUT.tar.gz]
#   bash openvpn-multi.sh restore <BUNDLE.tar.gz> [--fix-conflicts]
#   bash openvpn-multi.sh import <OVPN_DIR> [PASS_FILE]
#   bash openvpn-multi.sh install [--bundle FILE | --from-dir DIR [--auth-file FILE]] [--fix-conflicts]
#   bash openvpn-multi.sh update-ca <SOURCE_OVPN>
#   bash openvpn-multi.sh check | status | check-conflicts | start | stop | restart [NAME] | logs <NAME> | uninstall
set -euo pipefail

OVPN_DIR="${OVPN_DIR:-/etc/openvpn}"
LOG_DIR="${OVPN_DIR}/log"
SYSCTL_FILE="/etc/sysctl.d/99-openvpn-pbr.conf"
SUBNET_PREFIX="${SUBNET_PREFIX:-10.163.0}"
BASE_ID="${BASE_ID:-100}"

red()    { printf '\033[31m%s\033[0m\n' "$*"; }
green()  { printf '\033[32m%s\033[0m\n' "$*"; }
yellow() { printf '\033[33m%s\033[0m\n' "$*"; }
die()    { red "$*" >&2; exit 1; }

need_root() {
  [[ ${EUID} -eq 0 ]] || die "请使用 root 运行此脚本"
}

install_packages() {
  local need=()
  for bin in openvpn ip iptables curl tar; do
    command -v "$bin" >/dev/null 2>&1 || need+=("$bin")
  done
  if [[ ${#need[@]} -eq 0 ]]; then
    return 0
  fi
  echo ">>> 安装依赖: openvpn iproute2 iptables curl tar ..."
  if command -v apt-get >/dev/null 2>&1; then
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -y
    apt-get install -y openvpn iproute2 iptables curl tar
  elif command -v dnf >/dev/null 2>&1; then
    dnf install -y epel-release || true
    dnf install -y openvpn iproute iptables curl tar
  elif command -v yum >/dev/null 2>&1; then
    yum install -y epel-release || true
    yum install -y openvpn iproute iptables curl tar
  else
    die "未识别的包管理器，请手动安装 openvpn、iproute2、iptables、curl、tar"
  fi
}

configure_sysctl() {
  mkdir -p /etc/sysctl.d
  cat > "$SYSCTL_FILE" <<'EOF'
# Required for multi-tun OpenVPN policy-based routing (10.163.0.1xx on lo -> tunX)
net.ipv4.ip_forward = 1
net.ipv4.conf.all.rp_filter = 2
net.ipv4.conf.default.rp_filter = 2
EOF
  sysctl -p "$SYSCTL_FILE" >/dev/null 2>&1 || sysctl --system >/dev/null 2>&1 || true
  green "已配置内核转发与宽松反向路径校验 (rp_filter=2)"
}

install_hooks() {
  mkdir -p "$OVPN_DIR" "$LOG_DIR"
  chmod 755 "$OVPN_DIR" "$LOG_DIR"

  cat > "${OVPN_DIR}/route-up.sh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ -n "${dev:-}" && -n "${route_vpn_ip:-}" && -n "${route_table_id:-}" ]] || exit 0
ip addr replace "${route_vpn_ip}/32" dev lo
while ip rule del from "${route_vpn_ip}/32" lookup "${route_table_id}" 2>/dev/null; do :; done
ip route replace default dev "${dev}" table "${route_table_id}"
ip rule add from "${route_vpn_ip}/32" lookup "${route_table_id}"
while iptables -w 10 -t nat -D POSTROUTING -s "${route_vpn_ip}/32" -o "${dev}" -j MASQUERADE 2>/dev/null; do :; done
iptables -w 10 -t nat -A POSTROUTING -s "${route_vpn_ip}/32" -o "${dev}" -j MASQUERADE
exit 0
EOF

  cat > "${OVPN_DIR}/route-down.sh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ -n "${dev:-}" && -n "${route_vpn_ip:-}" && -n "${route_table_id:-}" ]] || exit 0
while iptables -w 10 -t nat -D POSTROUTING -s "${route_vpn_ip}/32" -o "${dev}" -j MASQUERADE 2>/dev/null; do :; done
while ip rule del from "${route_vpn_ip}/32" lookup "${route_table_id}" 2>/dev/null; do :; done
ip route del default dev "${dev}" table "${route_table_id}" 2>/dev/null || true
ip addr del "${route_vpn_ip}/32" dev lo 2>/dev/null || true
exit 0
EOF

  chmod 755 "${OVPN_DIR}/route-up.sh" "${OVPN_DIR}/route-down.sh"
  green "已安装并发安全版策略路由钩子: ${OVPN_DIR}/route-{up,down}.sh"
}

list_confs() {
  shopt -s nullglob
  local files=("${OVPN_DIR}"/*.conf)
  shopt -u nullglob
  if [[ ${#files[@]} -gt 0 ]]; then
    printf '%s\n' "${files[@]}" | sort
  fi
}

extract_field() {
  local file="$1" pattern="$2"
  awk "$pattern" "$file" | head -1
}

check_conflicts() {
  local fix="${1:-0}"
  declare -A used_tun=() used_ip=() used_tbl=()
  local conflicts=0
  local confs=()
  mapfile -t confs < <(list_confs)
  if [[ ${#confs[@]} -eq 0 ]]; then
    yellow "未在 ${OVPN_DIR} 找到任何 .conf 配置文件"
    return 0
  fi

  # First pass: collect existing IDs to find max free tun index if fixing
  local max_tun=0
  for conf in "${confs[@]}"; do
    local t
    t=$(awk '/^dev[[:space:]]+tun[0-9]+/{sub(/^tun/,"",$2); print $2; exit}' "$conf")
    if [[ "$t" =~ ^[0-9]+$ && "$t" -gt "$max_tun" ]]; then
      max_tun="$t"
    fi
  done

  for conf in "${confs[@]}"; do
    local name tun ip tbl has_conflict=0
    name=$(basename "$conf" .conf)
    tun=$(awk '/^dev[[:space:]]+/{print $2; exit}' "$conf")
    ip=$(awk '/^setenv[[:space:]]+route_vpn_ip[[:space:]]+/{print $3; exit}' "$conf")
    tbl=$(awk '/^setenv[[:space:]]+route_table_id[[:space:]]+/{print $3; exit}' "$conf")

    if [[ -n "$tun" && -n "${used_tun[$tun]:-}" ]]; then
      yellow "冲突: ${name}.conf 与 ${used_tun[$tun]}.conf 共用网卡 ${tun}"
      has_conflict=1
    fi
    if [[ -n "$ip" && -n "${used_ip[$ip]:-}" ]]; then
      yellow "冲突: ${name}.conf 与 ${used_ip[$ip]}.conf 共用源 IP ${ip}"
      has_conflict=1
    fi
    if [[ -n "$tbl" && -n "${used_tbl[$tbl]:-}" ]]; then
      yellow "冲突: ${name}.conf 与 ${used_tbl[$tbl]}.conf 共用路由表 ${tbl}"
      has_conflict=1
    fi

    if (( has_conflict == 1 )); then
      conflicts=$((conflicts + 1))
      if (( fix == 1 )); then
        max_tun=$((max_tun + 1))
        local new_tun="tun${max_tun}"
        local new_id=$((BASE_ID + max_tun))
        local new_ip="${SUBNET_PREFIX}.${new_id}"
        sed -i -E "s|^dev[[:space:]]+.*|dev ${new_tun}|" "$conf"
        sed -i -E "s|^setenv[[:space:]]+route_vpn_ip[[:space:]]+.*|setenv route_vpn_ip ${new_ip}|" "$conf"
        sed -i -E "s|^setenv[[:space:]]+route_table_id[[:space:]]+.*|setenv route_table_id ${new_id}|" "$conf"
        green "已自动修复 ${name}.conf -> ${new_tun} / ${new_ip} / table ${new_id}"
        tun="$new_tun"; ip="$new_ip"; tbl="$new_id"
      fi
    fi

    [[ -n "$tun" ]] && used_tun["$tun"]="$name"
    [[ -n "$ip" ]] && used_ip["$ip"]="$name"
    [[ -n "$tbl" ]] && used_tbl["$tbl"]="$name"
  done

  if (( conflicts == 0 )); then
    green "检查通过：${#confs[@]} 个配置文件无 tun / IP / 路由表冲突"
    return 0
  elif (( fix == 1 )); then
    green "已修复 ${conflicts} 处配置冲突"
    return 0
  else
    yellow "发现 ${conflicts} 处冲突；可运行 'bash $0 check-conflicts --fix' 自动分配独立 tun/IP"
    return 1
  fi
}

next_free_tun_num() {
  declare -A used=()
  local confs=()
  mapfile -t confs < <(list_confs)
  for conf in "${confs[@]}"; do
    local t
    t=$(awk '/^dev[[:space:]]+tun[0-9]+/{sub(/^tun/,"",$2); print $2; exit}' "$conf")
    [[ "$t" =~ ^[0-9]+$ ]] && used["$t"]=1
  done
  local n=0
  while [[ -n "${used[$n]:-}" ]]; do
    n=$((n + 1))
  done
  echo "$n"
}

sanitize_name() {
  local raw="$1"
  raw="${raw%.ovpn}"
  raw="${raw%.conf}"
  raw=$(printf '%s' "$raw" | tr '[:upper:]' '[:lower:]' | sed -E 's/[^a-z0-9_-]+/_/g; s/^_+|_+$//g')
  [[ -n "$raw" ]] || raw="vpn"
  printf '%s' "$raw"
}

do_import() {
  local src_dir="${1:-}" auth_file="${2:-}"
  [[ -n "$src_dir" && -d "$src_dir" ]] || die "用法: bash $0 import <OVPN目录> [pass.txt路径]"

  mkdir -p "$OVPN_DIR" "$LOG_DIR"
  if [[ -n "$auth_file" ]]; then
    [[ -f "$auth_file" ]] || die "找不到认证文件: $auth_file"
    install -m 600 "$auth_file" "${OVPN_DIR}/pass.txt"
    green "已导入账号密码文件 -> ${OVPN_DIR}/pass.txt (600)"
  fi

  shopt -s nullglob
  local ovpns=("$src_dir"/*.ovpn "$src_dir"/*.conf)
  shopt -u nullglob
  [[ ${#ovpns[@]} -gt 0 ]] || die "目录 ${src_dir} 中未找到 .ovpn 或 .conf 文件"

  local count=0
  for src in "${ovpns[@]}"; do
    local base name dst tun_num tbl_id vpn_ip
    base=$(basename "$src")
    name=$(sanitize_name "$base")
    dst="${OVPN_DIR}/${name}.conf"

    if [[ -f "$dst" ]]; then
      tun_num=$(awk '/^dev[[:space:]]+tun[0-9]+/{sub(/^tun/,"",$2); print $2; exit}' "$dst")
    else
      tun_num=""
    fi
    if [[ -z "$tun_num" ]]; then
      tun_num=$(next_free_tun_num)
    fi
    tbl_id=$((BASE_ID + tun_num))
    if (( tbl_id > 250 )); then
      die "可用 10.163.0.x 地址已超过 250，请减少配置数量或调整 BASE_ID"
    fi
    vpn_ip="${SUBNET_PREFIX}.${tbl_id}"

    # Strip old dev/route/hook/log directives cleanly and rewrite with standardized PBR config.
    awk '
      /^[[:space:]]*#/ && /Policy Routing Config/ { next }
      /^[[:space:]]*(dev|route-nopull|script-security|route-up|route-pre-down|up|down|log|log-append)[[:space:]]/ { next }
      /^[[:space:]]*route-nopull[[:space:]]*$/ { next }
      /^[[:space:]]*setenv[[:space:]]+(route_vpn_ip|route_table_id)[[:space:]]/ { next }
      { print }
    ' "$src" > "${dst}.tmp"

    if [[ -f "${OVPN_DIR}/pass.txt" ]]; then
      sed -i -E '/^[[:space:]]*auth-user-pass([[:space:]]|$)/d' "${dst}.tmp"
    fi

    {
      printf 'dev tun%d\n' "$tun_num"
      printf 'route-nopull\n'
      if [[ -f "${OVPN_DIR}/pass.txt" ]]; then
        printf 'auth-user-pass %s/pass.txt\n' "$OVPN_DIR"
      fi
      cat "${dst}.tmp"
      cat <<EOF

# Policy Routing Config
setenv route_vpn_ip ${vpn_ip}
setenv route_table_id ${tbl_id}
script-security 2
route-up ${OVPN_DIR}/route-up.sh
route-pre-down ${OVPN_DIR}/route-down.sh
log ${LOG_DIR}/${name}.log
EOF
    } > "$dst"
    rm -f "${dst}.tmp"
    chmod 600 "$dst"
    printf '导入 %-20s -> tun%-3d  %-14s  table %d\n' "${name}.conf" "$tun_num" "$vpn_ip" "$tbl_id"
    count=$((count + 1))
  done
  green "共导入 ${count} 个 OpenVPN 国家配置到 ${OVPN_DIR}"
}

do_backup() {
  local out="${1:-/root/openvpn-migrate-$(date +%Y%m%d-%H%M%S).tar.gz}"
  [[ -d "$OVPN_DIR" ]] || die "目录不存在: $OVPN_DIR"

  local items=()
  shopt -s nullglob
  for f in "${OVPN_DIR}"/*.conf "${OVPN_DIR}"/pass.txt* "${OVPN_DIR}"/route-up.sh "${OVPN_DIR}"/route-down.sh; do
    [[ -f "$f" ]] && items+=("$(basename "$f")")
  done
  shopt -u nullglob
  [[ ${#items[@]} -gt 0 ]] || die "${OVPN_DIR} 中没有可备份的配置"

  umask 077
  mkdir -p "$(dirname "$out")"
  tar -czf "$out" -C "$OVPN_DIR" "${items[@]}"
  chmod 600 "$out"
  green "已打包 ${#items[@]} 个文件 -> ${out} (权限 600)"
  echo "搬家方式："
  echo "  1) scp ${out} root@新服务器IP:/root/"
  echo "  2) 在新服务器运行: bash openvpn-multi.sh restore /root/$(basename "$out")"
}

extract_bundle() {
  local bundle="$1"
  [[ -f "$bundle" ]] || die "找不到备份包: $bundle"
  mkdir -p "$OVPN_DIR" "$LOG_DIR"
  tar -xzf "$bundle" -C "$OVPN_DIR"
  # Ensure auth-user-pass and log paths point cleanly inside OVPN_DIR
  local confs=()
  mapfile -t confs < <(list_confs)
  for conf in "${confs[@]}"; do
    local name
    name=$(basename "$conf" .conf)
    sed -i -E "s|^route-up[[:space:]]+.*|route-up ${OVPN_DIR}/route-up.sh|" "$conf"
    sed -i -E "s|^route-pre-down[[:space:]]+.*|route-pre-down ${OVPN_DIR}/route-down.sh|" "$conf"
    if ! grep -q '^log ' "$conf"; then
      printf 'log %s/%s.log\n' "$LOG_DIR" "$name" >> "$conf"
    fi
    chmod 600 "$conf"
  done
  shopt -s nullglob
  for pf in "${OVPN_DIR}"/pass.txt*; do
    chmod 600 "$pf"
  done
  shopt -u nullglob
  green "已解压迁移包到 ${OVPN_DIR} (共 ${#confs[@]} 个 .conf)"
}

do_update_ca() {
  local src_ovpn="${1:-}"
  [[ -f "$src_ovpn" ]] || die "用法: bash $0 update-ca <含最新CA的.ovpn文件>"
  local new_ca
  new_ca=$(sed -n '/<ca>/,/<\/ca>/p' "$src_ovpn")
  [[ -n "$new_ca" ]] || die "未在 ${src_ovpn} 中找到 <ca>...</ca> 块"

  local confs=()
  mapfile -t confs < <(list_confs)
  [[ ${#confs[@]} -gt 0 ]] || die "${OVPN_DIR} 中无 .conf 文件"

  for conf in "${confs[@]}"; do
    awk -v newca="$new_ca" '
      /<ca>/ { print newca; skip=1; next }
      /<\/ca>/ { skip=0; next }
      !skip { print }
    ' "$conf" > "${conf}.tmp" && mv -f "${conf}.tmp" "$conf"
    chmod 600 "$conf"
  done
  green "已批量更新 ${#confs[@]} 个配置的 CA 证书"
}

enable_and_start_all() {
  local confs=()
  mapfile -t confs < <(list_confs)
  [[ ${#confs[@]} -gt 0 ]] || die "${OVPN_DIR} 中没有 .conf 配置可启动"

  systemctl daemon-reload
  for conf in "${confs[@]}"; do
    local name
    name=$(basename "$conf" .conf)
    chmod 600 "$conf"
    systemctl enable "openvpn@${name}" >/dev/null 2>&1 || true
    systemctl restart "openvpn@${name}"
  done
  green "已启用并启动 ${#confs[@]} 个 openvpn@* 服务"
}

do_check() {
  local confs=()
  mapfile -t confs < <(list_confs)
  [[ ${#confs[@]} -gt 0 ]] || { yellow "未在 ${OVPN_DIR} 找到任何 .conf"; return 1; }

  local tmpdir
  tmpdir=$(mktemp -d)

  for conf in "${confs[@]}"; do
    (
      local name tun ip tbl svc trace out_ip colo loc st
      name=$(basename "$conf" .conf)
      tun=$(awk '/^dev[[:space:]]+/{print $2; exit}' "$conf")
      ip=$(awk '/^setenv[[:space:]]+route_vpn_ip[[:space:]]+/{print $3; exit}' "$conf")
      tbl=$(awk '/^setenv[[:space:]]+route_table_id[[:space:]]+/{print $3; exit}' "$conf")
      svc=$(systemctl is-active "openvpn@${name}" 2>/dev/null || echo inactive)
      if [[ -n "$ip" ]] && ip -4 addr show dev lo | grep -qF "${ip}/32"; then
        trace=$(curl -4 --noproxy '' -fsS --max-time 6 --interface "$ip" https://1.1.1.1/cdn-cgi/trace 2>/dev/null || true)
        out_ip=$(sed -n 's/^ip=//p' <<<"$trace" | tr -d '\r' | head -1)
        colo=$(sed -n 's/^colo=//p' <<<"$trace" | tr -d '\r' | head -1)
        loc=$(sed -n 's/^loc=//p' <<<"$trace" | tr -d '\r' | head -1)
        if [[ -n "$out_ip" ]]; then
          st="OK"
        else
          st="TIMEOUT"
        fi
      else
        out_ip="-"; colo="-"; loc="-"; st="NO_TUN"
      fi
      printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' \
        "$name" "$svc" "${tun:--}" "${ip:--}" "${tbl:--}" "${out_ip:--}" "${colo:--}" "${loc:--}" "$st" > "${tmpdir}/${name}"
    ) &
  done
  wait

  printf '%-16s %-9s %-6s %-14s %-5s %-16s %-5s %-4s %s\n' \
    "NAME" "SERVICE" "TUN" "BIND_IP" "TABLE" "EXIT_IP" "COLO" "LOC" "STATUS"
  local ok=0 total=0
  for conf in "${confs[@]}"; do
    local name
    name=$(basename "$conf" .conf)
    IFS=$'\t' read -r n svc tun ip tbl out_ip colo loc st < "${tmpdir}/${name}"
    printf '%-16s %-9s %-6s %-14s %-5s %-16s %-5s %-4s %s\n' \
      "$n" "$svc" "$tun" "$ip" "$tbl" "$out_ip" "$colo" "$loc" "$st"
    total=$((total + 1))
    [[ "$st" == "OK" ]] && ok=$((ok + 1))
  done
  rm -rf "$tmpdir"
  echo "---"
  echo "总计: ${ok}/${total} 条 OpenVPN 隧道连通"
}

do_install() {
  need_root
  local bundle="" from_dir="" auth_file="" fix_conflicts=0
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --bundle) bundle="${2:-}"; shift 2 ;;
      --from-dir) from_dir="${2:-}"; shift 2 ;;
      --auth-file) auth_file="${2:-}"; shift 2 ;;
      --fix-conflicts) fix_conflicts=1; shift ;;
      *) die "未知参数: $1" ;;
    esac
  done

  install_packages
  configure_sysctl
  if [[ -n "$bundle" ]]; then
    extract_bundle "$bundle"
  elif [[ -n "$from_dir" ]]; then
    do_import "$from_dir" "$auth_file"
  fi
  # Always install the latest concurrency-safe PBR hooks after extracting bundle
  install_hooks
  check_conflicts "$fix_conflicts" || true
  enable_and_start_all
  echo "等待隧道建立 (8s)..."
  sleep 8
  do_check
}

do_uninstall() {
  need_root
  local confs=()
  mapfile -t confs < <(list_confs)
  for conf in "${confs[@]}"; do
    local name
    name=$(basename "$conf" .conf)
    systemctl disable --now "openvpn@${name}" 2>/dev/null || true
  done
  rm -f "$SYSCTL_FILE"
  green "已停止并禁用全部 openvpn@* 服务（配置文件保留在 ${OVPN_DIR}，如需彻底删除请手动 rm）"
}

cmd="${1:-help}"
shift || true

case "$cmd" in
  install)
    do_install "$@"
    ;;
  restore)
    bundle="${1:-}"
    [[ -n "$bundle" ]] || die "用法: bash $0 restore <备份包.tar.gz> [--fix-conflicts]"
    shift
    do_install --bundle "$bundle" "$@"
    ;;
  backup)
    need_root
    do_backup "${1:-}"
    ;;
  import)
    need_root
    do_import "$@"
    ;;
  update-ca)
    need_root
    do_update_ca "${1:-}"
    if systemctl list-units 'openvpn@*' --no-legend 2>/dev/null | grep -q 'openvpn@'; then
      systemctl restart 'openvpn@*'
      green "已重启全部 openvpn@* 服务"
    fi
    ;;
  check-conflicts)
    fix=0
    [[ "${1:-}" == "--fix" ]] && fix=1
    check_conflicts "$fix"
    ;;
  check|status)
    do_check
    ;;
  start)
    need_root
    enable_and_start_all
    ;;
  stop)
    need_root
    systemctl stop 'openvpn@*' 2>/dev/null || true
    green "已停止全部 openvpn@* 服务"
    ;;
  restart)
    need_root
    if [[ -n "${1:-}" ]]; then
      systemctl restart "openvpn@${1}"
      green "已重启 openvpn@${1}"
    else
      systemctl restart 'openvpn@*'
      green "已重启全部 openvpn@* 服务"
    fi
    ;;
  logs)
    [[ -n "${1:-}" ]] || die "用法: bash $0 logs <配置名>"
    tail -n 100 "${LOG_DIR}/${1}.log" 2>/dev/null || journalctl -u "openvpn@${1}" -n 100 --no-pager
    ;;
  uninstall)
    do_uninstall
    ;;
  *)
    cat <<'EOF'
多国家 OpenVPN + 策略路由 (10.163.0.1xx -> tunX) 一键搭建与搬家脚本

用法:
  bash openvpn-multi.sh backup [输出路径.tar.gz]              # 旧服务器：打包 /etc/openvpn 迁移包 (600 权限)
  bash openvpn-multi.sh restore <迁移包.tar.gz> [--fix-conflicts]  # 新服务器：一键安装依赖+还原并启动全部国家
  bash openvpn-multi.sh import <原始.ovpn目录> [pass.txt]     # 从原始 .ovpn 批量生成带策略路由的 .conf
  bash openvpn-multi.sh install [--bundle FILE | --from-dir DIR [--auth-file FILE]] [--fix-conflicts]
  bash openvpn-multi.sh update-ca <最新.ovpn>                 # 批量更新所有配置的 CA 证书并重启
  bash openvpn-multi.sh check                                 # 并发检测全部隧道出口 IP、地区、Cloudflare 机房
  bash openvpn-multi.sh check-conflicts [--fix]               # 检测/自动修复重复 tun / 源 IP / 路由表冲突
  bash openvpn-multi.sh start | stop | restart [NAME] | logs <NAME> | uninstall
EOF
    ;;
esac
