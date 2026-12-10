package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

const (
	warpKeepaliveSeconds = 25
	claimTTL             = 75 * time.Second
	watchdogInterval     = 25 * time.Second
	probeTimeout         = 5 * time.Second
	verifyTimeout        = 4 * time.Second
)

// Confirmed Cloudflare WARP IPv4 prefixes and UDP ports.
var (
	defaultWARPPrefixes = []string{
		"162.159.192",
		"162.159.195",
		"188.114.96",
		"188.114.97",
		"188.114.98",
		"188.114.99",
	}
	defaultWARPPorts = []int{
		2408, 4500, 500, 1701,
		854, 859, 864, 878, 880, 890, 891, 894, 903, 908,
		928, 934, 939, 942, 943, 945, 946, 955, 968, 987, 988,
		1002, 1010, 1014, 1018, 1070, 1074, 1180, 1387, 1843,
		2371, 2506, 3138, 3476, 3581, 3854, 4177, 4198, 4233,
		5279, 5956, 7103, 7152, 7156, 7281, 7559, 8319, 8742, 8854, 8886,
	}
)

type TraceResult struct {
	IPv4 string
	Colo string
	Loc  string
	Warp string
	FL   string
}

type WarpTunnel struct {
	dev            *device.Device
	tnet           *netstack.Net
	proxyTransport *http.Transport
	ipMode         string
	endpoint       string
	bindIP         netip.Addr

	metaMu      sync.RWMutex
	exitIPv4    string
	colo        string
	loc         string
	warpStatus  string
	connectedAt time.Time

	connMu    sync.Mutex
	openConns map[net.Conn]struct{}
	closed    bool

	closeOnce sync.Once
}

func openWarpTunnel(profile *WarpProfile, endpoint string, bindIP netip.Addr, ipMode string) (*WarpTunnel, error) {
	resolvedEP, err := resolveEndpointIPv4(endpoint)
	if err != nil {
		return nil, fmt.Errorf("resolve endpoint %q: %w", endpoint, err)
	}

	localAddrs := []netip.Addr{profile.LocalV4}
	dnsAddrs := append([]netip.Addr(nil), profile.DNSV4...)
	if ipMode != "ipv4" && profile.LocalV6.IsValid() {
		localAddrs = append(localAddrs, profile.LocalV6)
		dnsAddrs = append(dnsAddrs, profile.DNSV6...)
	}

	tunDev, tnet, err := netstack.CreateNetTUN(localAddrs, dnsAddrs, profile.MTU)
	if err != nil {
		return nil, fmt.Errorf("create netstack tun: %w", err)
	}

	dev := device.NewDevice(tunDev, NewSrcIPBind(bindIP), device.NewLogger(device.LogLevelSilent, ""))
	uapi := fmt.Sprintf(
		"private_key=%s\npublic_key=%s\nendpoint=%s\nallowed_ip=0.0.0.0/0\nallowed_ip=::/0\npersistent_keepalive_interval=%d\n",
		profile.PrivateKeyHex,
		profile.PublicKeyHex,
		resolvedEP,
		warpKeepaliveSeconds,
	)
	if err := dev.IpcSet(uapi); err != nil {
		dev.Close()
		return nil, fmt.Errorf("wireguard IpcSet: %w", err)
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		return nil, fmt.Errorf("wireguard Up: %w", err)
	}

	wt := &WarpTunnel{
		dev:         dev,
		tnet:        tnet,
		ipMode:      ipMode,
		endpoint:    resolvedEP,
		bindIP:      bindIP,
		connectedAt: time.Now().UTC(),
		openConns:   make(map[net.Conn]struct{}),
	}
	wt.proxyTransport = &http.Transport{
		Proxy:                 nil,
		DialContext:           wt.DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          64,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	return wt, nil
}

func resolveEndpointIPv4(endpoint string) (string, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(endpoint))
	if err != nil {
		return "", err
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return net.JoinHostPort(addr.String(), port), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err != nil || len(ips) == 0 {
		return "", fmt.Errorf("resolve %s: %w", host, err)
	}
	return net.JoinHostPort(ips[0].String(), port), nil
}

func (wt *WarpTunnel) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	// Never allow dialing outside WireGuard netstack; strictly honor ipMode.
	switch wt.ipMode {
	case "ipv4":
		return wt.tnet.DialContext(ctx, "tcp4", address)
	case "prefer-ipv4":
		conn, err := wt.tnet.DialContext(ctx, "tcp4", address)
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
		// Only fall back to IPv6 when the target has no IPv4 address.
		if isNoSuitableAddressErr(err) {
			return wt.tnet.DialContext(ctx, "tcp6", address)
		}
		return nil, err
	default:
		return wt.tnet.DialContext(ctx, "tcp", address)
	}
}

func isNoSuitableAddressErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no suitable address") || strings.Contains(msg, "missing address")
}

func (wt *WarpTunnel) ProbeTrace(ctx context.Context, cfIP string) (*TraceResult, error) {
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			return wt.tnet.DialContext(dctx, "tcp4", net.JoinHostPort(cfIP, "443"))
		},
		TLSClientConfig: &tls.Config{
			ServerName: cfIP,
			MinVersion: tls.VersionTLS12,
		},
		DisableKeepAlives:     true,
		ForceAttemptHTTP2:     false,
		TLSHandshakeTimeout:   probeTimeout,
		ResponseHeaderTimeout: probeTimeout,
	}
	defer tr.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+cfIP+"/cdn-cgi/trace", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "warp-http-proxy/2.0")

	resp, err := tr.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("trace HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if err != nil {
		return nil, err
	}
	return parseTraceBody(string(body))
}

func parseTraceBody(body string) (*TraceResult, error) {
	res := &TraceResult{}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "ip":
			res.IPv4 = v
		case "colo":
			res.Colo = v
		case "loc":
			res.Loc = v
		case "warp":
			res.Warp = v
		case "fl":
			res.FL = v
		}
	}
	if res.Warp != "on" && res.Warp != "plus" {
		return nil, fmt.Errorf("WARP not active (warp=%q ip=%q)", res.Warp, res.IPv4)
	}
	addr, err := netip.ParseAddr(res.IPv4)
	if err != nil || !addr.Is4() {
		return nil, fmt.Errorf("non-IPv4 trace exit %q", res.IPv4)
	}
	return res, nil
}

func (wt *WarpTunnel) VerifyStableIPv4(ctx context.Context) (*TraceResult, error) {
	c1, cancel1 := context.WithTimeout(ctx, probeTimeout)
	defer cancel1()
	t1, err := wt.ProbeTrace(c1, "1.1.1.1")
	if err != nil {
		return nil, err
	}

	c2, cancel2 := context.WithTimeout(ctx, verifyTimeout)
	defer cancel2()
	t2, err := wt.ProbeTrace(c2, "1.0.0.1")
	if err != nil {
		return nil, err
	}
	if t1.IPv4 != t2.IPv4 {
		return nil, fmt.Errorf("unstable IPv4 egress (%s vs %s)", t1.IPv4, t2.IPv4)
	}

	wt.setMeta(t1)
	return t1, nil
}

func (wt *WarpTunnel) setMeta(tr *TraceResult) {
	wt.metaMu.Lock()
	wt.exitIPv4 = tr.IPv4
	wt.colo = tr.Colo
	wt.loc = tr.Loc
	wt.warpStatus = tr.Warp
	wt.metaMu.Unlock()
}

func (wt *WarpTunnel) Meta() (ip, colo, loc, warpStatus, endpoint string, since time.Time) {
	wt.metaMu.RLock()
	defer wt.metaMu.RUnlock()
	return wt.exitIPv4, wt.colo, wt.loc, wt.warpStatus, wt.endpoint, wt.connectedAt
}

func (wt *WarpTunnel) TrackConn(c net.Conn) bool {
	wt.connMu.Lock()
	defer wt.connMu.Unlock()
	if wt.closed {
		return false
	}
	if wt.openConns == nil {
		wt.openConns = make(map[net.Conn]struct{})
	}
	wt.openConns[c] = struct{}{}
	return true
}

func (wt *WarpTunnel) UntrackConn(c net.Conn) {
	wt.connMu.Lock()
	delete(wt.openConns, c)
	wt.connMu.Unlock()
}

func (wt *WarpTunnel) Close() {
	wt.closeOnce.Do(func() {
		wt.connMu.Lock()
		wt.closed = true
		conns := make([]net.Conn, 0, len(wt.openConns))
		for c := range wt.openConns {
			conns = append(conns, c)
		}
		wt.openConns = nil
		wt.connMu.Unlock()

		for _, c := range conns {
			_ = c.Close()
		}
		if wt.proxyTransport != nil {
			wt.proxyTransport.CloseIdleConnections()
		}
		if wt.dev != nil {
			wt.dev.Close()
		}
	})
}

type EndpointPicker struct {
	custom []string
	mu     sync.Mutex
	idx    int
}

func NewEndpointPicker(customCSV string) *EndpointPicker {
	var custom []string
	for _, raw := range strings.Split(customCSV, ",") {
		raw = strings.TrimSpace(raw)
		if raw != "" {
			custom = append(custom, raw)
		}
	}
	return &EndpointPicker{custom: custom}
}

func (p *EndpointPicker) NextBatch(n int) []string {
	out := make([]string, 0, n)
	if len(p.custom) > 0 {
		p.mu.Lock()
		for i := 0; i < n; i++ {
			out = append(out, p.custom[p.idx%len(p.custom)])
			p.idx++
		}
		p.mu.Unlock()
		return out
	}

	seen := make(map[string]struct{}, n)
	for len(out) < n {
		pfx := defaultWARPPrefixes[rand.IntN(len(defaultWARPPrefixes))]
		oct := 1 + rand.IntN(254)
		port := defaultWARPPorts[rand.IntN(len(defaultWARPPorts))]
		ep := fmt.Sprintf("%s.%d:%d", pfx, oct, port)
		if _, dup := seen[ep]; dup {
			continue
		}
		seen[ep] = struct{}{}
		out = append(out, ep)
	}
	return out
}

func (wt *WarpTunnel) BindIPString() string {
	if !wt.bindIP.IsValid() {
		return ""
	}
	return wt.bindIP.String()
}

type TunnelManager struct {
	slot       int
	instanceID string
	ipMode     string
	batchSize  int
	profile    *WarpProfile
	coord      *ClaimCoordinator
	picker     *EndpointPicker
	bindPool   *BindIPPool

	active atomic.Pointer[WarpTunnel]
	huntMu sync.Mutex
}

func NewTunnelManager(
	slot int,
	instanceID, ipMode string,
	batchSize int,
	profile *WarpProfile,
	coord *ClaimCoordinator,
	picker *EndpointPicker,
	bindPool *BindIPPool,
) *TunnelManager {
	if batchSize < 1 {
		batchSize = 6
	}
	if bindPool == nil {
		bindPool, _ = NewBindIPPool("")
	}
	return &TunnelManager{
		slot:       slot,
		instanceID: instanceID,
		ipMode:     ipMode,
		batchSize:  batchSize,
		profile:    profile,
		coord:      coord,
		picker:     picker,
		bindPool:   bindPool,
	}
}

func (m *TunnelManager) Current() *WarpTunnel {
	return m.active.Load()
}

func (m *TunnelManager) ClearActive() {
	old := m.active.Swap(nil)
	if old != nil {
		old.Close()
	}
	_ = m.coord.Release(m.slot, m.instanceID)
}

func (m *TunnelManager) SwapActive(newTun *WarpTunnel) {
	old := m.active.Swap(newTun)
	if old != nil && old != newTun {
		old.Close()
	}
}

func buildAvoidSet(ips ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(ips))
	for _, raw := range ips {
		for _, part := range strings.Split(raw, ",") {
			if ip := strings.TrimSpace(part); ip != "" {
				set[ip] = struct{}{}
			}
		}
	}
	return set
}

// AcquireUnique hunts in parallel batches until it establishes and atomically claims
// a live WARP tunnel with an IPv4 exit not held by any other active slot and not in avoidIPs.
func (m *TunnelManager) AcquireUnique(ctx context.Context, avoidIPs map[string]struct{}, preferAvoidBind netip.Addr, maxRounds int) (*WarpTunnel, error) {
	m.huntMu.Lock()
	defer m.huntMu.Unlock()
	return m.acquireLocked(ctx, avoidIPs, preferAvoidBind, maxRounds)
}

func (m *TunnelManager) acquireLocked(ctx context.Context, avoidIPs map[string]struct{}, preferAvoidBind netip.Addr, maxRounds int) (*WarpTunnel, error) {
	seenCounts := make(map[string]int)
	for round := 1; maxRounds == 0 || round <= maxRounds; round++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		used, _ := m.coord.UsedIPs(m.slot)
		winner, batchSeen, err := m.runProbeBatch(ctx, avoidIPs, preferAvoidBind, used)
		for ip, cnt := range batchSeen {
			seenCounts[ip] += cnt
		}
		if err == nil && winner != nil {
			ip, colo, loc, warpStatus, ep, _ := winner.Meta()
			log.Printf("slot=%d acquired unique WARP IPv4=%s (colo=%s loc=%s warp=%s bind_ip=%s endpoint=%s round=%d)",
				m.slot, ip, colo, loc, warpStatus, displayBindIP(winner.BindIPString()), ep, round)
			return winner, nil
		}

		if round == 1 || round%5 == 0 {
			log.Printf("slot=%d hunting unique IPv4 (round=%d claimed_by_others=%s seen=%s)",
				m.slot, round, formatUsedMap(used), formatCountMap(seenCounts))
		}

		delay := 200 * time.Millisecond
		if maxRounds == 0 {
			if round >= 30 {
				delay = 5 * time.Second
			} else if round >= 15 {
				delay = 1500 * time.Millisecond
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}

	return nil, fmt.Errorf("no alternative unique IPv4 found after %d rounds", maxRounds)
}

func displayBindIP(s string) string {
	if s == "" {
		return "default"
	}
	return s
}

func (m *TunnelManager) runProbeBatch(
	parentCtx context.Context,
	avoidIPs map[string]struct{},
	preferAvoidBind netip.Addr,
	usedSnapshot map[string]int,
) (*WarpTunnel, map[string]int, error) {
	endpoints := m.picker.NextBatch(m.batchSize)
	bindIPs := m.bindPool.PickBatch(m.batchSize, preferAvoidBind)
	batchCtx, cancelBatch := context.WithCancel(parentCtx)
	defer cancelBatch()

	var (
		winMu  sync.Mutex
		winner *WarpTunnel
		seenMu sync.Mutex
		seen   = make(map[string]int)
		wg     sync.WaitGroup
	)

	for i, ep := range endpoints {
		bindIP := bindIPs[i]
		wg.Add(1)
		go func(endpoint string, srcIP netip.Addr) {
			defer wg.Done()
			tun, err := openWarpTunnel(m.profile, endpoint, srcIP, m.ipMode)
			if err != nil {
				if batchCtx.Err() == nil {
					m.bindPool.MarkFailed(srcIP)
				}
				return
			}
			keep := false
			defer func() {
				if !keep {
					tun.Close()
				}
			}()

			// First fast trace check against 1.1.1.1 before doing double-verification.
			c1, cancel1 := context.WithTimeout(batchCtx, probeTimeout)
			tr1, err := tun.ProbeTrace(c1, "1.1.1.1")
			cancel1()
			if err != nil {
				// Only penalize this OpenVPN bind IP when the failure wasn't caused by another candidate winning.
				if batchCtx.Err() == nil {
					m.bindPool.MarkFailed(srcIP)
				}
				return
			}
			m.bindPool.MarkSuccess(srcIP)

			seenMu.Lock()
			seen[tr1.IPv4]++
			seenMu.Unlock()

			// Fast pre-filter before doing the second probe or acquiring flock.
			if _, avoided := avoidIPs[tr1.IPv4]; avoided {
				return
			}
			if _, taken := usedSnapshot[tr1.IPv4]; taken {
				return
			}

			// Verify stability on a second Cloudflare anycast IP before claiming.
			c2, cancel2 := context.WithTimeout(batchCtx, verifyTimeout)
			tr2, err := tun.ProbeTrace(c2, "1.0.0.1")
			cancel2()
			if err != nil || tr2.IPv4 != tr1.IPv4 {
				return
			}
			tun.setMeta(tr1)

			// Atomically claim under both in-process batch lock and cross-container flock.
			winMu.Lock()
			if winner != nil {
				winMu.Unlock()
				return
			}
			claimed, _, err := m.coord.TryClaim(
				m.slot,
				m.instanceID,
				tr1.IPv4,
				tr1.Colo,
				tr1.Loc,
				tun.endpoint,
				tun.BindIPString(),
				claimTTL,
				func() bool { return winner == nil && batchCtx.Err() == nil },
			)
			if err == nil && claimed {
				winner = tun
				keep = true
				cancelBatch()
			}
			winMu.Unlock()
		}(ep, bindIP)
	}

	wg.Wait()
	if winner != nil {
		return winner, seen, nil
	}
	return nil, seen, errors.New("batch found no unclaimed IPv4")
}

func (m *TunnelManager) EnsureReady(ctx context.Context) {
	// Stagger initial burst slightly across slots 1..5 to reduce simultaneous collisions.
	stagger := time.Duration(m.slot-1) * 350 * time.Millisecond
	if stagger > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(stagger):
		}
	}
	m.huntMu.Lock()
	defer m.huntMu.Unlock()
	tun, err := m.acquireLocked(ctx, nil, netip.Addr{}, 0)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("slot=%d initial acquisition stopped: %v", m.slot, err)
		}
		return
	}
	m.SwapActive(tun)
}

func (m *TunnelManager) Rotate(ctx context.Context, extraAvoid []string, maxRounds int) (oldIP, newIP, endpoint, bindIP, colo, loc string, err error) {
	if maxRounds <= 0 {
		maxRounds = 40
	}
	m.huntMu.Lock()
	defer m.huntMu.Unlock()
	var oldBind netip.Addr
	oldBindStr := ""
	cur := m.Current()
	if cur != nil {
		oldIP, _, _, _, _, _ = cur.Meta()
		oldBind = cur.bindIP
		oldBindStr = cur.BindIPString()
	}
	avoid := buildAvoidSet(append([]string{oldIP}, extraAvoid...)...)
	log.Printf("slot=%d rotation requested (current_ipv4=%s bind_ip=%s avoid=%s max_rounds=%d)",
		m.slot, oldIP, displayBindIP(oldBindStr), formatSet(avoid), maxRounds)
	tun, err := m.acquireLocked(ctx, avoid, oldBind, maxRounds)
	if err != nil {
		log.Printf("slot=%d rotation did not find a different free IPv4 (%v); keeping current tunnel (%s)", m.slot, err, oldIP)
		return oldIP, oldIP, "", "", "", "", err
	}
	m.SwapActive(tun)
	newIP, colo, loc, _, endpoint, _ = tun.Meta()
	bindIP = tun.BindIPString()
	log.Printf("slot=%d rotated cleanly from %s to %s (colo=%s loc=%s bind_ip=%s endpoint=%s)",
		m.slot, oldIP, newIP, colo, loc, displayBindIP(bindIP), endpoint)
	return oldIP, newIP, endpoint, bindIP, colo, loc, nil
}

func formatSet(s map[string]struct{}) string {
	if len(s) == 0 {
		return "none"
	}
	out := make([]string, 0, len(s))
	for k := range s {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func (m *TunnelManager) RunWatchdog(ctx context.Context) {
	ticker := time.NewTicker(watchdogInterval)
	defer ticker.Stop()

	consecutiveFailures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Skip tick if an acquisition or manual rotation is actively running.
			if !m.huntMu.TryLock() {
				continue
			}

			tun := m.Current()
			if tun == nil {
				m.huntMu.Unlock()
				log.Printf("slot=%d watchdog: no active tunnel; hunting unique IPv4", m.slot)
				if fresh, err := m.AcquireUnique(ctx, nil, netip.Addr{}, 0); err == nil && fresh != nil {
					m.SwapActive(fresh)
					consecutiveFailures = 0
				}
				continue
			}

			probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			tr, err := tun.ProbeTrace(probeCtx, "1.1.1.1")
			cancel()

			if err != nil {
				consecutiveFailures++
				log.Printf("slot=%d watchdog probe failed (%d/2, bind_ip=%s): %v", m.slot, consecutiveFailures, displayBindIP(tun.BindIPString()), err)
				needRehunt := consecutiveFailures >= 2
				failedBind := tun.bindIP
				if needRehunt {
					log.Printf("slot=%d watchdog: tunnel unhealthy; dropping active tunnel and re-hunting", m.slot)
					m.bindPool.MarkFailed(failedBind)
					m.ClearActive()
					consecutiveFailures = 0
				}
				m.huntMu.Unlock()
				if needRehunt {
					if fresh, err := m.AcquireUnique(ctx, nil, failedBind, 0); err == nil && fresh != nil {
						m.SwapActive(fresh)
					}
				}
				continue
			}

			consecutiveFailures = 0
			oldIP, _, _, _, ep, _ := tun.Meta()
			ok, conflictSlot, err := m.coord.Refresh(m.slot, m.instanceID, tr.IPv4, tr.Colo, tr.Loc, ep, tun.BindIPString(), claimTTL)
			if err != nil {
				log.Printf("slot=%d watchdog claim refresh error: %v", m.slot, err)
				m.huntMu.Unlock()
				continue
			}
			if !ok {
				log.Printf("slot=%d watchdog: IPv4 %s conflicts with slot %d; yielding and re-hunting", m.slot, tr.IPv4, conflictSlot)
				prevBind := tun.bindIP
				m.ClearActive()
				m.huntMu.Unlock()
				if fresh, err := m.AcquireUnique(ctx, buildAvoidSet(tr.IPv4), prevBind, 0); err == nil && fresh != nil {
					m.SwapActive(fresh)
				}
				continue
			}
			if oldIP != tr.IPv4 {
				log.Printf("slot=%d watchdog: IPv4 drifted %s -> %s (still unique; claim updated)", m.slot, oldIP, tr.IPv4)
			}
			tun.setMeta(tr)
			m.huntMu.Unlock()
		}
	}
}

func formatUsedMap(m map[string]int) string {
	if len(m) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(m))
	for ip, slot := range m {
		parts = append(parts, fmt.Sprintf("%s(slot%d)", ip, slot))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func formatCountMap(m map[string]int) string {
	if len(m) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(m))
	for ip, cnt := range m {
		parts = append(parts, fmt.Sprintf("%s=%d", ip, cnt))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}
