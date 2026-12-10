package main

import (
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/conn"
)

func TestParseWGProfile(t *testing.T) {
	priv := base64.StdEncoding.EncodeToString(make([]byte, 32))
	pub := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	raw := `
[Interface]
PrivateKey = ` + priv + `
Address = 172.16.0.2/32, 2606:4700:110:8426:99dc:589b:5359:4b49/128
DNS = 1.1.1.1, 1.0.0.1, 2606:4700:4700::1111
MTU = 1280

[Peer]
PublicKey = ` + pub + `
AllowedIPs = 0.0.0.0/0, ::/0
Endpoint = engage.cloudflareclient.com:2408
`
	prof, err := parseWGProfile(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("parseWGProfile failed: %v", err)
	}
	if prof.LocalV4.String() != "172.16.0.2" {
		t.Fatalf("unexpected LocalV4: %s", prof.LocalV4)
	}
	if !prof.LocalV6.Is6() {
		t.Fatalf("expected valid LocalV6, got %s", prof.LocalV6)
	}
	if len(prof.PrivateKeyHex) != 64 || len(prof.PublicKeyHex) != 64 {
		t.Fatalf("expected 64-char hex keys, got %d / %d", len(prof.PrivateKeyHex), len(prof.PublicKeyHex))
	}
	if prof.MTU != 1280 {
		t.Fatalf("unexpected MTU: %d", prof.MTU)
	}
	if len(prof.DNSV4) != 2 || len(prof.DNSV6) != 1 {
		t.Fatalf("unexpected DNS counts: v4=%d v6=%d", len(prof.DNSV4), len(prof.DNSV6))
	}
}

func TestParseTraceBody(t *testing.T) {
	valid := "fl=633f50\nh=1.1.1.1\nip=104.28.222.46\ncolo=SIN\nloc=SG\nwarp=on\n"
	tr, err := parseTraceBody(valid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tr.IPv4 != "104.28.222.46" || tr.Colo != "SIN" || tr.Loc != "SG" || tr.Warp != "on" {
		t.Fatalf("unexpected trace result: %+v", tr)
	}

	if _, err := parseTraceBody("ip=104.28.222.46\nwarp=off\n"); err == nil {
		t.Fatal("expected error for warp=off")
	}
	if _, err := parseTraceBody("ip=2a09:bac5::1\nwarp=on\n"); err == nil {
		t.Fatal("expected error for IPv6 trace")
	}
}

func TestClaimCoordinatorUniquenessAndTieBreak(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_800_000_000, 0)

	coord, err := NewClaimCoordinator(dir)
	if err != nil {
		t.Fatalf("NewClaimCoordinator: %v", err)
	}
	coord.bootID = "boot-1"
	coord.nowFunc = func() time.Time { return now }

	// Concurrent claims for the same IP across 5 slots: exactly 1 must win.
	var wg sync.WaitGroup
	winners := 0
	var mu sync.Mutex
	for slot := 1; slot <= 5; slot++ {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			claimed, _, err := coord.TryClaim(s, "inst-"+string(rune('0'+s)), "104.28.222.43", "SIN", "SG", "162.159.192.1:2408", "10.163.0.133", 60*time.Second, nil)
			if err != nil {
				t.Errorf("slot %d TryClaim error: %v", s, err)
				return
			}
			if claimed {
				mu.Lock()
				winners++
				mu.Unlock()
			}
		}(slot)
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("expected exactly 1 winner for same IP, got %d", winners)
	}

	// Reset and verify deterministic tie-break: lower slot wins, higher yields.
	for s := 1; s <= 5; s++ {
		_ = coord.ClearSlot(s)
	}
	ok, _, err := coord.TryClaim(1, "inst-1", "104.28.222.43", "SIN", "SG", "ep1", "", 60*time.Second, nil)
	if err != nil || !ok {
		t.Fatalf("slot 1 claim failed: ok=%v err=%v", ok, err)
	}
	ok, conflict, err := coord.Refresh(3, "inst-3", "104.28.222.43", "SIN", "SG", "ep3", "", 60*time.Second)
	if err != nil || ok || conflict != 1 {
		t.Fatalf("expected slot 3 to yield to slot 1: ok=%v conflict=%d err=%v", ok, conflict, err)
	}

	// Verify expiry prunes stale claims.
	now = now.Add(61 * time.Second)
	ok, _, err = coord.TryClaim(2, "inst-2", "104.28.222.43", "SIN", "SG", "ep2", "", 60*time.Second, nil)
	if err != nil || !ok {
		t.Fatalf("expected expired slot 1 claim to be pruned so slot 2 can claim: ok=%v err=%v", ok, err)
	}

	// Verify boot_id change invalidates previous boot claims immediately.
	coord.bootID = "boot-2"
	ok, _, err = coord.TryClaim(4, "inst-4", "104.28.222.43", "SIN", "SG", "ep4", "", 60*time.Second, nil)
	if err != nil || !ok {
		t.Fatalf("expected previous boot_id claim to be invalidated: ok=%v err=%v", ok, err)
	}

	// Release only removes matching instanceID.
	if err := coord.Release(4, "wrong-inst"); err != nil {
		t.Fatalf("Release wrong-inst: %v", err)
	}
	used, err := coord.UsedIPs(1)
	if err != nil || used["104.28.222.43"] != 4 {
		t.Fatalf("wrong instanceID should not release slot 4: %+v", used)
	}
	if err := coord.Release(4, "inst-4"); err != nil {
		t.Fatalf("Release inst-4: %v", err)
	}
	used, err = coord.UsedIPs(1)
	if err != nil || len(used) != 0 {
		t.Fatalf("expected empty used map after Release, got %+v", used)
	}
}

func TestProxyAuthAndNoDirectFallback(t *testing.T) {
	coord, err := NewClaimCoordinator(t.TempDir())
	if err != nil {
		t.Fatalf("coordinator: %v", err)
	}
	mgr := NewTunnelManager(1, "inst-1", "ipv4", 4, &WarpProfile{}, coord, NewEndpointPicker(""), nil)
	expected := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret"))
	h := newProxyHandler(expected, mgr)

	// Missing auth -> 407
	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusProxyAuthRequired {
		t.Fatalf("expected 407, got %d", rec.Code)
	}
	if rec.Header().Get("Proxy-Authenticate") == "" {
		t.Fatal("missing Proxy-Authenticate header")
	}

	// Wrong password -> 407
	req = httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("alice:wrong")))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusProxyAuthRequired {
		t.Fatalf("expected 407 on wrong password, got %d", rec.Code)
	}

	// Valid auth but no active unique WARP tunnel -> 503 (never direct fallback!)
	req = httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	req.Header.Set("Proxy-Authorization", expected)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when WARP not ready, got %d", rec.Code)
	}
}

func TestStripHopByHopHeaders(t *testing.T) {
	h := http.Header{}
	h.Add("Connection", "keep-alive, X-Custom-Hop")
	h.Add("X-Custom-Hop", "drop-me")
	h.Add("Proxy-Authorization", "Basic xxx")
	h.Add("X-Keep", "ok")

	stripHopByHopHeaders(h)

	if h.Get("Connection") != "" || h.Get("X-Custom-Hop") != "" || h.Get("Proxy-Authorization") != "" {
		t.Fatalf("hop-by-hop headers were not stripped: %+v", h)
	}
	if h.Get("X-Keep") != "ok" {
		t.Fatalf("regular header stripped unexpectedly: %+v", h)
	}
}

func TestEndpointPicker(t *testing.T) {
	p := NewEndpointPicker("")
	batch := p.NextBatch(6)
	if len(batch) != 6 {
		t.Fatalf("expected 6 endpoints, got %d", len(batch))
	}
	seen := map[string]bool{}
	for _, ep := range batch {
		if seen[ep] {
			t.Fatalf("duplicate endpoint in batch: %s", ep)
		}
		seen[ep] = true
	}

	custom := NewEndpointPicker("162.159.192.1:2408, 188.114.96.1:4500")
	cb := custom.NextBatch(3)
	if cb[0] != "162.159.192.1:2408" || cb[1] != "188.114.96.1:4500" || cb[2] != "162.159.192.1:2408" {
		t.Fatalf("unexpected custom batch: %+v", cb)
	}
}

func TestBuildAvoidSetAndConnTracking(t *testing.T) {
	avoid := buildAvoidSet("104.28.222.43", "104.28.222.46, 104.28.254.47", "")
	if len(avoid) != 3 {
		t.Fatalf("expected 3 IPs in avoid set, got %d: %+v", len(avoid), avoid)
	}
	for _, ip := range []string{"104.28.222.43", "104.28.222.46", "104.28.254.47"} {
		if _, ok := avoid[ip]; !ok {
			t.Fatalf("missing expected IP %s in avoid set", ip)
		}
	}

	c1, c2 := net.Pipe()
	defer c2.Close()

	wt := &WarpTunnel{}
	if !wt.TrackConn(c1) {
		t.Fatal("expected TrackConn to succeed before Close")
	}
	wt.Close()

	// Closing WarpTunnel must close tracked active CONNECT connections immediately.
	if _, err := c1.Write([]byte("x")); err == nil {
		t.Fatal("expected tracked connection to be closed when WarpTunnel closes")
	}
	if wt.TrackConn(c2) {
		t.Fatal("expected TrackConn to fail after Close")
	}
}

func TestBindIPPoolDiscoveryCooldownAndAvoid(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	pool, err := NewBindIPPool("auto:10.163.0.0/24")
	if err != nil {
		t.Fatalf("NewBindIPPool: %v", err)
	}
	pool.nowFn = func() time.Time { return now }
	pool.listAddrsFn = func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)},
			&net.IPNet{IP: net.ParseIP("10.163.0.106"), Mask: net.CIDRMask(32, 32)},
			&net.IPNet{IP: net.ParseIP("10.163.0.133"), Mask: net.CIDRMask(32, 32)},
			&net.IPNet{IP: net.ParseIP("10.163.0.125"), Mask: net.CIDRMask(32, 32)},
		}, nil
	}
	pool.mu.Lock()
	pool.refreshLocked(true)
	pool.mu.Unlock()

	all := pool.AllIPs()
	if len(all) != 3 {
		t.Fatalf("expected 3 discovered IPs, got %v", all)
	}

	// Put 10.163.0.106 on cooldown after 2 failures.
	ip106 := netip.MustParseAddr("10.163.0.106")
	ip133 := netip.MustParseAddr("10.163.0.133")
	pool.MarkFailed(ip106)
	pool.MarkFailed(ip106)

	batch := pool.PickBatch(2, ip133)
	if len(batch) != 2 {
		t.Fatalf("expected 2 IPs, got %d", len(batch))
	}
	for _, ip := range batch {
		if ip == ip106 {
			t.Fatalf("cooled-down IP %s should be skipped when healthy IPs exist", ip106)
		}
	}
	// preferAvoid (ip133) should be deferred behind the non-avoided healthy IP (10.163.0.125).
	if batch[0] != netip.MustParseAddr("10.163.0.125") {
		t.Fatalf("expected preferred IP 10.163.0.125 first, got %v", batch)
	}

	// Cooldown expires after bindCooldownDuration.
	now = now.Add(bindCooldownDuration + time.Second)
	seen106 := false
	for i := 0; i < 10; i++ {
		for _, ip := range pool.PickBatch(3, netip.Addr{}) {
			if ip == ip106 {
				seen106 = true
			}
		}
	}
	if !seen106 {
		t.Fatal("expected 10.163.0.106 to become eligible again after cooldown")
	}
}

func TestSrcIPBindLoopbackUDP(t *testing.T) {
	b1 := NewSrcIPBind(netip.MustParseAddr("127.0.0.1"))
	b2 := NewSrcIPBind(netip.MustParseAddr("127.0.0.1"))

	fns1, port1, err := b1.Open(0)
	if err != nil {
		t.Fatalf("b1.Open: %v", err)
	}
	defer b1.Close()

	fns2, port2, err := b2.Open(0)
	if err != nil {
		t.Fatalf("b2.Open: %v", err)
	}
	defer b2.Close()

	ep2, err := b1.ParseEndpoint(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port2).String())
	if err != nil {
		t.Fatalf("ParseEndpoint: %v", err)
	}
	if err := b1.Send([][]byte{[]byte("hello-wg")}, ep2); err != nil {
		t.Fatalf("Send: %v", err)
	}

	bufs := [][]byte{make([]byte, 64)}
	sizes := make([]int, 1)
	eps := make([]conn.Endpoint, 1)
	n, err := fns2[0](bufs, sizes, eps)
	if err != nil || n != 1 || string(bufs[0][:sizes[0]]) != "hello-wg" {
		t.Fatalf("recv failed: n=%d err=%v payload=%q", n, err, string(bufs[0][:sizes[0]]))
	}
	if eps[0].DstToString() != netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port1).String() {
		t.Fatalf("unexpected sender endpoint: %s", eps[0].DstToString())
	}

	// Closing must cause recvFn to return net.ErrClosed.
	_ = b1.Close()
	if _, err := fns1[0](bufs, sizes, eps); err == nil {
		t.Fatal("expected error reading from closed bind")
	}
}
