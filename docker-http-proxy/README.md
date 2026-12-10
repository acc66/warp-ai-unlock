# Docker 多 WARP HTTP 代理（10 独立不同 IPv4 出口 + 支持 OpenVPN 多国源池）

同一台服务器部署 10 个独立的内置 WARP WireGuard HTTP/HTTPS 代理容器（端口 `40001–40010`），通过内置并行端点探测与跨容器原子锁协同，**强制每个实例获取互不相同的 WARP IPv4 出口**，并支持将 WARP 流量经由本机多国 OpenVPN 策略路由（`10.163.0.1xx`）接入全球多个 Cloudflare 机房。

## 特性

- **单镜像纯 Go 架构**：内置 `wireguard-go` + `gVisor netstack` + 认证 HTTP/CONNECT 代理，不依赖第三方 `warproxy` 镜像，运行时降权为 `nobody`（`65534:65534`、零 capabilities）。
- **强制不同 IPv4 出口**：所有实例共享 `warp-state` 卷并通过 `flock` 文件锁 + 75 秒租约 + `boot_id` 协同；并行探测多段 Cloudflare WARP 端点与端口，直接复用命中的活跃 WireGuard 隧道并原子占用该 IPv4，绝不分配重复 IPv4。
- **OpenVPN 多国源地址池（`WARP_BIND_IPS`）**：配合 [openvpn-multi](../openvpn-multi/README.md) 在 `.env` 中配置 `WARP_BIND_IPS=auto:10.163.0.0/24`（或白名单列表），无需修改宿主机 `iptables` / 路由表即可把 WARP 流量走多国 OpenVPN 接入全球 Cloudflare 机房（美/日/港/台/英/法/德/荷/瑞/加/西/芬等），失效隧道自动冷却跳过。也支持按槽位用 `WARP_BIND_IPS_1`–`WARP_BIND_IPS_10` 固定国家。
- **默认纯 IPv4 出站**：默认 `IP_MODE=ipv4`（可选 `prefer-ipv4` / `dual`），确保双栈网站也固定走各自独立的 WARP IPv4 出口。
- **无直连回退**：未获得唯一 WARP IPv4 或隧道断开时返回 HTTP `503`，绝不回退到宿主机直连 IP。
- **同步换 IP 与自动保活**：内置 `POST /rotate` 与 `-rotate` 同步轮换接口（断开旧隧道残留 `CONNECT` 连接，确保每次换 IP 真正变更）、`PersistentKeepalive=25` 与 25 秒 Watchdog 自愈。

## 一键安装或升级

需预先安装 Docker Engine、Compose v2、git、curl、openssl。

```bash
# 直连模式（不经过 OpenVPN）
bash <(curl -fsSL https://raw.githubusercontent.com/acc66/warp-ai-unlock/main/docker-http-proxy/install.sh)

# 结合多国 OpenVPN 策略路由（推荐，先运行 openvpn-multi）
WARP_BIND_IPS=auto:10.163.0.0/24 bash <(curl -fsSL https://raw.githubusercontent.com/acc66/warp-ai-unlock/main/docker-http-proxy/install.sh)
```

或在本目录直接运行 `bash install.sh`。升级时会自动保留 `.env` 与既有 `warp-config` 卷。

## 管理命令

```bash
cd /opt/warp-http-proxy/docker-http-proxy
bash manage.sh status                                    # 查看 10 个容器状态与健康检查
bash manage.sh check                                     # 并发检测 10 个端口的 WARP IPv4 出口、机房、绑定源 IP 与重复项
bash manage.sh rotate                                    # 全部 10 个端口同步换新 IP
bash manage.sh rotate 3                                  # 单独同步轮换 3 号实例（40003）出口 IPv4
bash manage.sh export YOUR_IP /root/warp-http-proxies.txt # 批量导出 user:pass@IP:port 到 .txt (600 权限)
bash manage.sh list YOUR_IP                              # 终端打印 10 条带密码代理地址（注意保密）
bash manage.sh logs 3                                    # 查看 3 号实例日志（不带参数查看全部）
bash manage.sh restart 3                                 # 重启 3 号实例（不影响其他实例）
bash manage.sh test                                      # 全套端到端验证（407 鉴权 + HTTPS/HTTP + 10 个唯一 IPv4）
bash manage.sh stop / start
```

## 远程测试

```bash
curl -x http://服务器公网IP:40001 -U '用户名:密码' https://www.cloudflare.com/cdn-cgi/trace
curl -x http://服务器公网IP:40001 -U '用户名:密码' https://api.ipify.org
```

期望返回 `warp=on`（或 `warp=plus`）以及 10 个端口互不相同的 IPv4 地址。

> 安全提示：请通过防火墙仅放行可信来源 IP 访问 TCP `40001–40010`；HTTP Basic 认证为明文传输，避免在不可信公网直接暴露。
