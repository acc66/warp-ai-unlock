package main

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.zx2c4.com/wireguard/conn"
)

const (
	defaultAutoBindCIDR  = "10.163.0.0/24"
	bindFailureThreshold = 2
	bindCooldownDuration = 2 * time.Minute
	bindRefreshInterval  = 60 * time.Second
)

type udpEndpoint struct {
	ap netip.AddrPort
}

func (e udpEndpoint) ClearSrc()           {}
func (e udpEndpoint) SrcToString() string { return "" }
func (e udpEndpoint) DstToString() string { return e.ap.String() }
func (e udpEndpoint) DstToBytes() []byte {
	b, _ := e.ap.MarshalBinary()
	return b
}
func (e udpEndpoint) DstIP() netip.Addr { return e.ap.Addr() }
func (e udpEndpoint) SrcIP() netip.Addr { return netip.Addr{} }

// srcIPBind implements wireguard-go's conn.Bind bound to a specific local IPv4 source address,
// letting Linux policy-based routing (e.g. ip rule from 10.163.0.1xx -> OpenVPN tunX) steer
// WireGuard UDP traffic without CAP_NET_ADMIN or modifying host iptables/routes.
type srcIPBind struct {
	srcIP netip.Addr
	mu    sync.RWMutex
	pc    *net.UDPConn
}

func NewSrcIPBind(srcIP netip.Addr) conn.Bind {
	if !srcIP.IsValid() {
		return conn.NewDefaultBind()
	}
	return &srcIPBind{srcIP: srcIP.Unmap()}
}

func (b *srcIPBind) Open(port uint16) ([]conn.ReceiveFunc, uint16, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pc != nil {
		return nil, 0, conn.ErrBindAlreadyOpen
	}
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{
		IP:   b.srcIP.AsSlice(),
		Port: int(port),
	})
	if err != nil {
		return nil, 0, err
	}
	b.pc = pc
	actualPort := uint16(pc.LocalAddr().(*net.UDPAddr).Port)

	recvFn := func(packets [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		n, addrPort, err := pc.ReadFromUDPAddrPort(packets[0])
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return 0, net.ErrClosed
			}
			return 0, err
		}
		addrPort = netip.AddrPortFrom(addrPort.Addr().Unmap(), addrPort.Port())
		sizes[0] = n
		eps[0] = udpEndpoint{ap: addrPort}
		return 1, nil
	}
	return []conn.ReceiveFunc{recvFn}, actualPort, nil
}

func (b *srcIPBind) Close() error {
	b.mu.Lock()
	pc := b.pc
	b.pc = nil
	b.mu.Unlock()
	if pc != nil {
		return pc.Close()
	}
	return nil
}

func (b *srcIPBind) SetMark(uint32) error { return nil }
func (b *srcIPBind) BatchSize() int       { return 1 }

func (b *srcIPBind) ParseEndpoint(s string) (conn.Endpoint, error) {
	ap, err := netip.ParseAddrPort(strings.TrimSpace(s))
	if err != nil {
		return nil, err
	}
	return udpEndpoint{ap: netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())}, nil
}

func (b *srcIPBind) Send(bufs [][]byte, ep conn.Endpoint) error {
	b.mu.RLock()
	pc := b.pc
	b.mu.RUnlock()
	if pc == nil {
		return net.ErrClosed
	}
	uep, ok := ep.(udpEndpoint)
	if !ok {
		return conn.ErrWrongEndpointType
	}
	ap := netip.AddrPortFrom(uep.ap.Addr().Unmap(), uep.ap.Port())
	for _, buf := range bufs {
		if _, err := pc.WriteToUDPAddrPort(buf, ap); err != nil {
			return err
		}
	}
	return nil
}

type bindIPState struct {
	failures      int
	cooldownUntil time.Time
}

// BindIPPool manages optional source IPv4 binding (e.g. OpenVPN PBR source IPs 10.163.0.1xx)
// with automatic local interface discovery and per-IP failure cooldown.
type BindIPPool struct {
	spec        string
	autoPrefixes []netip.Prefix
	staticIPs   []netip.Addr

	mu          sync.Mutex
	discovered  []netip.Addr
	lastRefresh time.Time
	states      map[netip.Addr]*bindIPState
	listAddrsFn func() ([]net.Addr, error)
	nowFn       func() time.Time
}

func NewBindIPPool(spec string) (*BindIPPool, error) {
	p := &BindIPPool{
		spec:        strings.TrimSpace(spec),
		states:      make(map[netip.Addr]*bindIPState),
		listAddrsFn: net.InterfaceAddrs,
		nowFn:       time.Now,
	}
	if p.spec == "" {
		return p, nil
	}

	seenStatic := make(map[netip.Addr]struct{})
	for _, raw := range strings.Split(p.spec, ",") {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		lower := strings.ToLower(item)
		if lower == "auto" {
			pfx := netip.MustParsePrefix(defaultAutoBindCIDR)
			p.autoPrefixes = append(p.autoPrefixes, pfx)
			continue
		}
		if strings.HasPrefix(lower, "auto:") {
			cidr := strings.TrimSpace(item[5:])
			pfx, err := netip.ParsePrefix(cidr)
			if err != nil || !pfx.Addr().Is4() {
				return nil, fmt.Errorf("invalid auto bind CIDR %q", item)
			}
			p.autoPrefixes = append(p.autoPrefixes, pfx)
			continue
		}
		if strings.Contains(item, "/") {
			pfx, err := netip.ParsePrefix(item)
			if err != nil || !pfx.Addr().Is4() {
				return nil, fmt.Errorf("invalid bind CIDR %q", item)
			}
			p.autoPrefixes = append(p.autoPrefixes, pfx)
			continue
		}
		addr, err := netip.ParseAddr(item)
		if err != nil || !addr.Is4() {
			return nil, fmt.Errorf("invalid bind IPv4 %q", item)
		}
		addr = addr.Unmap()
		if _, dup := seenStatic[addr]; !dup {
			seenStatic[addr] = struct{}{}
			p.staticIPs = append(p.staticIPs, addr)
		}
	}

	p.refreshLocked(true)
	return p, nil
}

func (p *BindIPPool) refreshLocked(force bool) {
	if len(p.autoPrefixes) == 0 {
		return
	}
	now := p.nowFn()
	if !force && !p.lastRefresh.IsZero() && now.Sub(p.lastRefresh) < bindRefreshInterval {
		return
	}
	addrs, err := p.listAddrsFn()
	if err != nil {
		return
	}
	seen := make(map[netip.Addr]struct{})
	var found []netip.Addr
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil {
			continue
		}
		addr, ok := netip.AddrFromSlice(ip)
		if !ok {
			continue
		}
		addr = addr.Unmap()
		if !addr.Is4() {
			continue
		}
		for _, pfx := range p.autoPrefixes {
			if pfx.Contains(addr) {
				if _, dup := seen[addr]; !dup {
					seen[addr] = struct{}{}
					found = append(found, addr)
				}
				break
			}
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].Less(found[j]) })
	p.discovered = found
	p.lastRefresh = now
}

func (p *BindIPPool) AllIPs() []netip.Addr {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refreshLocked(false)
	return p.combinedLocked()
}

func (p *BindIPPool) combinedLocked() []netip.Addr {
	seen := make(map[netip.Addr]struct{}, len(p.staticIPs)+len(p.discovered))
	out := make([]netip.Addr, 0, len(p.staticIPs)+len(p.discovered))
	for _, ip := range p.staticIPs {
		if _, dup := seen[ip]; !dup {
			seen[ip] = struct{}{}
			out = append(out, ip)
		}
	}
	for _, ip := range p.discovered {
		if _, dup := seen[ip]; !dup {
			seen[ip] = struct{}{}
			out = append(out, ip)
		}
	}
	return out
}

func (p *BindIPPool) MarkSuccess(ip netip.Addr) {
	if !ip.IsValid() {
		return
	}
	p.mu.Lock()
	if st, ok := p.states[ip]; ok {
		st.failures = 0
		st.cooldownUntil = time.Time{}
	}
	p.mu.Unlock()
}

func (p *BindIPPool) MarkFailed(ip netip.Addr) {
	if !ip.IsValid() {
		return
	}
	p.mu.Lock()
	st, ok := p.states[ip]
	if !ok {
		st = &bindIPState{}
		p.states[ip] = st
	}
	st.failures++
	if st.failures >= bindFailureThreshold {
		st.cooldownUntil = p.nowFn().Add(bindCooldownDuration)
	}
	p.mu.Unlock()
}

// PickBatch returns n source bind IPs for parallel probing. If no bind IPs are configured,
// returns n invalid netip.Addr{} entries (meaning default route / 0.0.0.0 bind).
func (p *BindIPPool) PickBatch(n int, preferAvoid netip.Addr) []netip.Addr {
	if n < 1 {
		return nil
	}
	p.mu.Lock()
	p.refreshLocked(false)
	all := p.combinedLocked()
	if len(all) == 0 {
		p.mu.Unlock()
		return make([]netip.Addr, n)
	}

	now := p.nowFn()
	var healthy []netip.Addr
	for _, ip := range all {
		st := p.states[ip]
		if st == nil || !now.Before(st.cooldownUntil) {
			healthy = append(healthy, ip)
		}
	}
	if len(healthy) == 0 {
		// Safety fallback if everything is on cooldown: try all candidates.
		healthy = append([]netip.Addr(nil), all...)
	}
	p.mu.Unlock()

	var preferred, deferred []netip.Addr
	for _, ip := range healthy {
		if preferAvoid.IsValid() && ip == preferAvoid {
			deferred = append(deferred, ip)
		} else {
			preferred = append(preferred, ip)
		}
	}
	shuffleAddrs(preferred)
	shuffleAddrs(deferred)
	ordered := append(preferred, deferred...)

	out := make([]netip.Addr, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, ordered[i%len(ordered)])
	}
	return out
}

func shuffleAddrs(addrs []netip.Addr) {
	for i := len(addrs) - 1; i > 0; i-- {
		j := rand.IntN(i + 1)
		addrs[i], addrs[j] = addrs[j], addrs[i]
	}
}
