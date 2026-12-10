package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type config struct {
	Slot          int
	ProxyUser     string
	ProxyPass     string
	ListenAddr    string
	AdminAddr     string
	ConfigDir     string
	StateDir      string
	IPMode        string
	BatchSize     int
	WarpEndpoints string
	WarpBindIPs   string
}

func loadConfig() (*config, error) {
	slot := envInt("SLOT_ID", 1)
	if slot < 1 {
		return nil, fmt.Errorf("invalid SLOT_ID=%d", slot)
	}
	user := os.Getenv("PROXY_USER")
	pass := os.Getenv("PROXY_PASS")
	if user == "" || pass == "" {
		return nil, errors.New("PROXY_USER and PROXY_PASS are required")
	}
	ipMode := strings.ToLower(strings.TrimSpace(envStr("IP_MODE", "ipv4")))
	switch ipMode {
	case "ipv4", "prefer-ipv4", "dual":
	default:
		return nil, fmt.Errorf("invalid IP_MODE=%q (expected ipv4, prefer-ipv4, or dual)", ipMode)
	}
	return &config{
		Slot:          slot,
		ProxyUser:     user,
		ProxyPass:     pass,
		ListenAddr:    envStr("LISTEN_ADDR", ":8080"),
		AdminAddr:     envStr("ADMIN_ADDR", "127.0.0.1:8081"),
		ConfigDir:     envStr("WARP_CONFIG_DIR", "/config"),
		StateDir:      envStr("STATE_DIR", "/state"),
		IPMode:        ipMode,
		BatchSize:     envInt("PROBE_BATCH_SIZE", 6),
		WarpEndpoints: os.Getenv("WARP_ENDPOINTS"),
		WarpBindIPs:   os.Getenv("WARP_BIND_IPS"),
	}, nil
}

func envStr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func randomInstanceID(slot int) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("slot-%d-%s", slot, hex.EncodeToString(b[:]))
}

func runHealthcheck(adminAddr string) int {
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get("http://" + adminAddr + "/healthz")
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck error: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		fmt.Fprintf(os.Stderr, "unhealthy (%d): %s\n", resp.StatusCode, strings.TrimSpace(string(body)))
		return 1
	}
	return 0
}

func runRotateCLI(adminAddr, avoidCSV string, rounds int) int {
	q := url.Values{}
	if strings.TrimSpace(avoidCSV) != "" {
		q.Set("avoid", strings.TrimSpace(avoidCSV))
	}
	if rounds > 0 {
		q.Set("rounds", strconv.Itoa(rounds))
	}
	endpoint := "http://" + adminAddr + "/rotate"
	if enc := q.Encode(); enc != "" {
		endpoint += "?" + enc
	}
	client := &http.Client{Timeout: 120 * time.Second}
	req, err := http.NewRequest(http.MethodPost, endpoint, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "rotate request error: %v\n", err)
		return 1
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "rotate error: %v\n", err)
		return 1
	}
	defer resp.Body.Close()

	var result struct {
		Slot     int    `json:"slot"`
		Changed  bool   `json:"changed"`
		OldIPv4  string `json:"old_ipv4"`
		NewIPv4  string `json:"new_ipv4"`
		Colo     string `json:"colo"`
		Loc      string `json:"loc"`
		BindIP   string `json:"bind_ip"`
		Endpoint string `json:"endpoint"`
		Error    string `json:"error"`
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err := json.Unmarshal(body, &result); err != nil {
		fmt.Fprintf(os.Stderr, "rotate decode error (%d): %s\n", resp.StatusCode, strings.TrimSpace(string(body)))
		return 1
	}
	if resp.StatusCode != http.StatusOK || !result.Changed {
		fmt.Fprintf(os.Stderr, "slot=%d rotation unchanged (%s): %s\n", result.Slot, result.OldIPv4, result.Error)
		return 1
	}
	fmt.Printf("slot=%d\t%s\t->\t%s\t(%s/%s bind=%s ep=%s)\n",
		result.Slot, result.OldIPv4, result.NewIPv4, result.Colo, result.Loc, displayBindIP(result.BindIP), result.Endpoint)
	return 0
}

func main() {
	healthFlag := flag.Bool("healthcheck", false, "check local /healthz endpoint and exit")
	rotateFlag := flag.Bool("rotate", false, "synchronously rotate to a different unique WARP IPv4 via local /rotate")
	avoidFlag := flag.String("avoid", "", "comma-separated extra IPv4 addresses to avoid during -rotate")
	roundsFlag := flag.Int("rounds", 40, "max probe rounds during -rotate")
	flag.Parse()

	adminAddr := envStr("ADMIN_ADDR", "127.0.0.1:8081")
	if *healthFlag {
		os.Exit(runHealthcheck(adminAddr))
	}
	if *rotateFlag {
		os.Exit(runRotateCLI(adminAddr, *avoidFlag, *roundsFlag))
	}

	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	rootCtx, cancelRoot := context.WithCancel(context.Background())
	defer cancelRoot()

	coord, err := NewClaimCoordinator(cfg.StateDir)
	if err != nil {
		log.Fatalf("coordinator init failed: %v", err)
	}
	if err := coord.ClearSlot(cfg.Slot); err != nil {
		log.Printf("slot=%d warning clearing stale claim: %v", cfg.Slot, err)
	}

	profile, err := loadOrRegisterProfile(rootCtx, cfg.ConfigDir)
	if err != nil {
		log.Fatalf("WARP profile init failed: %v", err)
	}

	bindPool, err := NewBindIPPool(cfg.WarpBindIPs)
	if err != nil {
		log.Fatalf("WARP_BIND_IPS error: %v", err)
	}
	if ips := bindPool.AllIPs(); len(ips) > 0 {
		log.Printf("slot=%d OpenVPN/source bind pool enabled (%d local IPv4s from %q)", cfg.Slot, len(ips), cfg.WarpBindIPs)
	}

	instanceID := randomInstanceID(cfg.Slot)
	picker := NewEndpointPicker(cfg.WarpEndpoints)
	mgr := NewTunnelManager(cfg.Slot, instanceID, cfg.IPMode, cfg.BatchSize, profile, coord, picker, bindPool)

	expectedAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(cfg.ProxyUser+":"+cfg.ProxyPass))
	proxyHandler := newProxyHandler(expectedAuth, mgr)
	proxySrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           proxyHandler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       90 * time.Second,
	}

	adminMux := http.NewServeMux()
	adminMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		tun := mgr.Current()
		w.Header().Set("Content-Type", "application/json")
		if tun == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"slot":  cfg.Slot,
				"ready": false,
				"error": "acquiring unique WARP IPv4 exit",
			})
			return
		}
		ip, colo, loc, warpStatus, ep, since := tun.Meta()
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"slot":      cfg.Slot,
			"ready":     true,
			"ipv4":      ip,
			"colo":      colo,
			"loc":       loc,
			"warp":      warpStatus,
			"ip_mode":   cfg.IPMode,
			"bind_ip":   tun.BindIPString(),
			"endpoint":  ep,
			"connected": since.Format(time.RFC3339),
		})
	})
	adminMux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		claims, _ := coord.Snapshot()
		tun := mgr.Current()
		status := map[string]any{
			"slot":    cfg.Slot,
			"ip_mode": cfg.IPMode,
			"ready":   tun != nil,
			"claims":  claims,
		}
		if tun != nil {
			ip, colo, loc, warpStatus, ep, since := tun.Meta()
			status["ipv4"] = ip
			status["colo"] = colo
			status["loc"] = loc
			status["warp"] = warpStatus
			status["bind_ip"] = tun.BindIPString()
			status["endpoint"] = ep
			status["connected"] = since.Format(time.RFC3339)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(status)
	})
	adminMux.HandleFunc("/rotate", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		var extraAvoid []string
		if raw := strings.TrimSpace(r.URL.Query().Get("avoid")); raw != "" {
			extraAvoid = strings.Split(raw, ",")
		}
		rounds := 40
		if raw := strings.TrimSpace(r.URL.Query().Get("rounds")); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
				rounds = n
			}
		}

		rotCtx, cancel := context.WithTimeout(rootCtx, 110*time.Second)
		defer cancel()
		oldIP, newIP, ep, bindIP, colo, loc, err := mgr.Rotate(rotCtx, extraAvoid, rounds)

		w.Header().Set("Content-Type", "application/json")
		if err != nil || newIP == "" || newIP == oldIP {
			w.WriteHeader(http.StatusConflict)
			errMsg := ""
			if err != nil {
				errMsg = err.Error()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"slot":     cfg.Slot,
				"changed":  false,
				"old_ipv4": oldIP,
				"new_ipv4": newIP,
				"error":    errMsg,
			})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"slot":     cfg.Slot,
			"changed":  true,
			"old_ipv4": oldIP,
			"new_ipv4": newIP,
			"colo":     colo,
			"loc":      loc,
			"bind_ip":  bindIP,
			"endpoint": ep,
		})
	})
	adminSrv := &http.Server{
		Addr:              cfg.AdminAddr,
		Handler:           adminMux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Printf("slot=%d admin server listening on http://%s", cfg.Slot, cfg.AdminAddr)
		if err := adminSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("admin server failed: %v", err)
		}
	}()

	go func() {
		log.Printf("slot=%d HTTP proxy listening on %s (ip_mode=%s)", cfg.Slot, cfg.ListenAddr, cfg.IPMode)
		if err := proxySrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("proxy server failed: %v", err)
		}
	}()

	// Acquire initial unique WARP IPv4 tunnel, then start watchdog loop.
	go func() {
		mgr.EnsureReady(rootCtx)
		mgr.RunWatchdog(rootCtx)
	}()

	// Handle SIGHUP for on-demand IP rotation and SIGTERM/SIGINT for clean shutdown.
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)

	for {
		sig := <-sigCh
		switch sig {
		case syscall.SIGHUP:
			go func() {
				_, _, _, _, _, _, _ = mgr.Rotate(rootCtx, nil, 40)
			}()
		case syscall.SIGTERM, syscall.SIGINT:
			log.Printf("slot=%d shutting down (%s)", cfg.Slot, sig)
			cancelRoot()
			shutCtx, cancelShut := context.WithTimeout(context.Background(), 5*time.Second)
			_ = proxySrv.Shutdown(shutCtx)
			_ = adminSrv.Shutdown(shutCtx)
			cancelShut()
			mgr.ClearActive()
			return
		}
	}
}

func newProxyHandler(expectedAuth string, mgr *TunnelManager) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		supplied := r.Header.Get("Proxy-Authorization")
		if subtle.ConstantTimeCompare([]byte(supplied), []byte(expectedAuth)) != 1 {
			w.Header().Set("Proxy-Authenticate", `Basic realm="WARP"`)
			http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
			return
		}

		tun := mgr.Current()
		if tun == nil {
			http.Error(w, "WARP unique IPv4 tunnel not ready", http.StatusServiceUnavailable)
			return
		}

		if r.Method == http.MethodConnect {
			handleConnect(w, r, tun)
			return
		}
		handleHTTP(w, r, tun)
	})
}

func handleConnect(w http.ResponseWriter, r *http.Request, tun *WarpTunnel) {
	target := r.Host
	if _, _, err := net.SplitHostPort(target); err != nil {
		http.Error(w, "CONNECT requires host:port", http.StatusBadRequest)
		return
	}

	dialCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	upstream, err := tun.DialContext(dialCtx, "tcp", target)
	cancel()
	if err != nil {
		http.Error(w, "WARP upstream unavailable", http.StatusBadGateway)
		return
	}

	if !tun.TrackConn(upstream) {
		_ = upstream.Close()
		http.Error(w, "WARP tunnel rotating, retry", http.StatusServiceUnavailable)
		return
	}
	defer tun.UntrackConn(upstream)

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	client, buf, err := hijacker.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}

	if _, err := buf.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = client.Close()
		_ = upstream.Close()
		return
	}
	if err := buf.Flush(); err != nil {
		_ = client.Close()
		_ = upstream.Close()
		return
	}

	relayBidirectional(client, buf.Reader, upstream)
}

func relayBidirectional(client net.Conn, clientReader *bufio.Reader, upstream net.Conn) {
	defer client.Close()
	defer upstream.Close()

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		_, _ = io.Copy(upstream, clientReader)
		closeWrite(upstream)
	}()

	go func() {
		defer wg.Done()
		_, _ = io.Copy(client, upstream)
		closeWrite(client)
	}()

	wg.Wait()
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

func handleHTTP(w http.ResponseWriter, r *http.Request, tun *WarpTunnel) {
	if r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "absolute http URL required", http.StatusBadRequest)
		return
	}

	outbound := r.Clone(r.Context())
	outbound.RequestURI = ""
	stripHopByHopHeaders(outbound.Header)

	resp, err := tun.proxyTransport.RoundTrip(outbound)
	if err != nil {
		http.Error(w, "WARP upstream unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	respHeaders := resp.Header.Clone()
	stripHopByHopHeaders(respHeaders)
	for k, values := range respHeaders {
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Proxy-Connection",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

func stripHopByHopHeaders(h http.Header) {
	for _, connVal := range h.Values("Connection") {
		for _, field := range strings.Split(connVal, ",") {
			if name := strings.TrimSpace(field); name != "" {
				h.Del(name)
			}
		}
	}
	for _, name := range hopByHopHeaders {
		h.Del(name)
	}
}
