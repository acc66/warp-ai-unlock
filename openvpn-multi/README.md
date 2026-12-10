# 多国家 OpenVPN + 源地址策略路由一键搭建与搬家脚本

把多条 OpenVPN 国家线路（`tun0`, `tun1`, ...）自动绑定到 `lo` 上的独立源地址 `10.163.0.(100+N)`，配合策略路由表与 `MASQUERADE`，**不修改系统默认路由**，可供 `docker-http-proxy`（多国 WARP HTTP 代理）、`xoga`、`soga` 等按源 IP 直接分流。

> 安全说明：本仓库**不包含任何 VPN 账号密码、私钥或 `.ovpn`/`.conf` 证书**；搬家时通过本脚本在旧机器本地打包后用 `scp` 传到新机器还原。

## 一、服务器搬家（最快：3 条命令）

### 1. 在旧服务器打包 OpenVPN 配置

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/acc66/warp-ai-unlock/main/openvpn-multi/openvpn-multi.sh) backup /root/openvpn-migrate.tar.gz
```

只打包 `/etc/openvpn/*.conf`、`pass.txt*` 与钩子脚本，自动生成 `600` 权限压缩包。

### 2. 传到新服务器

```bash
scp /root/openvpn-migrate.tar.gz root@新服务器IP:/root/
```

### 3. 在新服务器一键还原并启动全部国家

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/acc66/warp-ai-unlock/main/openvpn-multi/openvpn-multi.sh) restore /root/openvpn-migrate.tar.gz --fix-conflicts
```

脚本会自动完成：
1. 安装 `openvpn`、`iproute2`、`iptables`、`curl`、`tar`
2. 写入 `/etc/sysctl.d/99-openvpn-pbr.conf`（开启 `ip_forward=1` 与 `rp_filter=2`，避免多 `tun` 回程丢包）
3. 解压迁移包并升级并发安全版 `route-up.sh` / `route-down.sh`（使用 `iptables -w 10` 防止并发启动锁冲突）
4. 检查并自动修复重复 `tunX` / `10.163.0.1xx` 冲突（带 `--fix-conflicts` 时）
5. 启用并启动全部 `openvpn@<国家>` systemd 服务，并并发检测每条线路出口 IP 与 Cloudflare 机房

### 4. 在新服务器一键部署 10 端口 OpenVPN+WARP HTTP 代理

```bash
WARP_BIND_IPS=auto:10.163.0.0/24 bash <(curl -fsSL https://raw.githubusercontent.com/acc66/warp-ai-unlock/main/docker-http-proxy/install.sh)
```

---

## 二、全新搭建（从原始 `.ovpn` 批量导入）

如果你是从 VPN 服务商刚下载了一批原始 `.ovpn` 文件（放到例如 `/root/raw-ovpn/`），并准备了账号密码文件 `/root/pass.txt`（两行：第一行用户名、第二行密码）：

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/acc66/warp-ai-unlock/main/openvpn-multi/openvpn-multi.sh) \
  install --from-dir /root/raw-ovpn --auth-file /root/pass.txt
```

脚本会自动为每个 `.ovpn` 分配独立的 `dev tunN`、`setenv route_vpn_ip 10.163.0.(100+N)`、`setenv route_table_id (100+N)`，写入 `route-nopull` 与钩子脚本，然后全部启动并检测连通性。

## 三、常用运维命令

```bash
bash openvpn-multi.sh check                    # 并发检测所有国家出口 IP、地区、Cloudflare 机房
bash openvpn-multi.sh check-conflicts --fix    # 检查/自动修复重复 tun 或 IP 冲突
bash openvpn-multi.sh update-ca new.ovpn       # 批量替换所有线路的 CA 证书并重启
bash openvpn-multi.sh restart jp33             # 单独重启某条线路（不带参数重启全部）
bash openvpn-multi.sh logs jp33                # 查看线路日志
bash openvpn-multi.sh stop / start
```
