package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	defaultWARPMTU       = 1280
	defaultWARPPubKey    = "bmXOC+F1FxEMF9dyiK2H5/1SUtzH0JuVo51h2wPfgyo="
	defaultWARPEndpoint  = "engage.cloudflareclient.com:2408"
	wgcfProfileFilename  = "wgcf-profile.conf"
	warpAccountFilename  = "warp-account.json"
)

type WarpProfile struct {
	PrivateKeyHex string
	PublicKeyHex  string
	LocalV4       netip.Addr
	LocalV6       netip.Addr
	DNSV4         []netip.Addr
	DNSV6         []netip.Addr
	MTU           int
	Endpoint      string
}

type warpRegRequest struct {
	Key       string `json:"key"`
	InstallID string `json:"install_id"`
	FCMToken  string `json:"fcm_token"`
	TOS       string `json:"tos"`
	Model     string `json:"model"`
	Type      string `json:"type"`
	Locale    string `json:"locale"`
}

type warpRegResponse struct {
	ID      string `json:"id"`
	Token   string `json:"token"`
	Account struct {
		ID          string `json:"id"`
		AccountType string `json:"account_type"`
		License     string `json:"license"`
	} `json:"account"`
	Config struct {
		Interface struct {
			Addresses struct {
				V4 string `json:"v4"`
				V6 string `json:"v6"`
			} `json:"addresses"`
		} `json:"interface"`
		Peers []struct {
			PublicKey string `json:"public_key"`
			Endpoint  struct {
				V4   string `json:"v4"`
				V6   string `json:"v6"`
				Host string `json:"host"`
			} `json:"endpoint"`
		} `json:"peers"`
	} `json:"config"`
}

func loadOrRegisterProfile(ctx context.Context, configDir string) (*WarpProfile, error) {
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("create config dir: %w", err)
	}
	profilePath := filepath.Join(configDir, wgcfProfileFilename)
	if _, err := os.Stat(profilePath); err == nil {
		prof, err := parseWGProfileFile(profilePath)
		if err != nil {
			return nil, fmt.Errorf("parse existing %s: %w", profilePath, err)
		}
		log.Printf("loaded existing WARP profile from %s (v4=%s v6=%s)", profilePath, prof.LocalV4, prof.LocalV6)
		return prof, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stat %s: %w", profilePath, err)
	}

	log.Printf("no existing WARP profile in %s; registering new Cloudflare WARP account", configDir)
	prof, err := registerAndSaveWARP(ctx, configDir, profilePath)
	if err != nil {
		return nil, err
	}
	log.Printf("registered new WARP account (v4=%s v6=%s)", prof.LocalV4, prof.LocalV6)
	return prof, nil
}

func registerAndSaveWARP(ctx context.Context, configDir, profilePath string) (*WarpProfile, error) {
	privKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate X25519 key: %w", err)
	}
	privB64 := base64.StdEncoding.EncodeToString(privKey.Bytes())
	pubB64 := base64.StdEncoding.EncodeToString(privKey.PublicKey().Bytes())

	client := &http.Client{Timeout: 20 * time.Second}
	apiVersions := []string{"v0a5641", "v0a2158"}

	var regResp *warpRegResponse
	var lastErr error
	for attempt := 1; attempt <= 6; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		ver := apiVersions[(attempt-1)%len(apiVersions)]
		regResp, lastErr = callWARPRegister(ctx, client, ver, pubB64)
		if lastErr == nil {
			break
		}
		backoff := time.Duration(attempt*3) * time.Second
		log.Printf("WARP registration attempt %d (%s) failed: %v; retrying in %s", attempt, ver, lastErr, backoff)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
	}
	if regResp == nil {
		return nil, fmt.Errorf("WARP registration failed after retries: %w", lastErr)
	}

	v4Str := strings.TrimSpace(regResp.Config.Interface.Addresses.V4)
	v6Str := strings.TrimSpace(regResp.Config.Interface.Addresses.V6)
	if v4Str == "" {
		return nil, errors.New("WARP registration returned empty IPv4 address")
	}
	peerPub := defaultWARPPubKey
	endpoint := defaultWARPEndpoint
	if len(regResp.Config.Peers) > 0 {
		if pk := strings.TrimSpace(regResp.Config.Peers[0].PublicKey); pk != "" {
			peerPub = pk
		}
		if ep := strings.TrimSpace(regResp.Config.Peers[0].Endpoint.Host); ep != "" {
			endpoint = ep
		}
	}

	var addrList []string
	addrList = append(addrList, ensureCIDR(v4Str, 32))
	if v6Str != "" {
		addrList = append(addrList, ensureCIDR(v6Str, 128))
	}

	confContent := fmt.Sprintf(`[Interface]
PrivateKey = %s
Address = %s
DNS = 1.1.1.1, 1.0.0.1, 2606:4700:4700::1111, 2606:4700:4700::1001
MTU = %d

[Peer]
PublicKey = %s
AllowedIPs = 0.0.0.0/0, ::/0
Endpoint = %s
`, privB64, strings.Join(addrList, ", "), defaultWARPMTU, peerPub, endpoint)

	if err := atomicWriteFile(profilePath, []byte(confContent), 0o600); err != nil {
		return nil, fmt.Errorf("write %s: %w", profilePath, err)
	}

	acctData, err := json.MarshalIndent(map[string]any{
		"device_id":    regResp.ID,
		"access_token": regResp.Token,
		"private_key":  privB64,
		"public_key":   pubB64,
		"account_id":   regResp.Account.ID,
		"account_type": regResp.Account.AccountType,
		"license_key":  regResp.Account.License,
		"created_at":   time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	if err == nil {
		_ = atomicWriteFile(filepath.Join(configDir, warpAccountFilename), acctData, 0o600)
	}

	return parseWGProfile(strings.NewReader(confContent))
}

func callWARPRegister(ctx context.Context, client *http.Client, apiVersion, pubKeyB64 string) (*warpRegResponse, error) {
	payload, err := json.Marshal(warpRegRequest{
		Key:       pubKeyB64,
		InstallID: "",
		FCMToken:  "",
		TOS:       time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Model:     "PC",
		Type:      "Android",
		Locale:    "en_US",
	})
	if err != nil {
		return nil, err
	}

	url := fmt.Sprintf("https://api.cloudflareclient.com/%s/reg", apiVersion)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("User-Agent", "okhttp/3.12.1")
	req.Header.Set("CF-Client-Version", "a-6.11-2223")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var out warpRegResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &out, nil
}

func ensureCIDR(addr string, bits int) string {
	if strings.Contains(addr, "/") {
		return addr
	}
	return fmt.Sprintf("%s/%d", addr, bits)
}

func parseWGProfileFile(path string) (*WarpProfile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseWGProfile(f)
}

func parseWGProfile(r io.Reader) (*WarpProfile, error) {
	prof := &WarpProfile{
		MTU:      defaultWARPMTU,
		Endpoint: defaultWARPEndpoint,
	}

	var section string
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.TrimSpace(v)

		switch section {
		case "interface":
			switch key {
			case "privatekey":
				h, err := wgKeyBase64ToHex(val)
				if err != nil {
					return nil, fmt.Errorf("invalid PrivateKey: %w", err)
				}
				prof.PrivateKeyHex = h
			case "address":
				for _, item := range strings.Split(val, ",") {
					item = strings.TrimSpace(item)
					if item == "" {
						continue
					}
					addr, err := parseIPOrPrefix(item)
					if err != nil {
						return nil, fmt.Errorf("invalid Address %q: %w", item, err)
					}
					if addr.Is4() && !prof.LocalV4.IsValid() {
						prof.LocalV4 = addr
					} else if addr.Is6() && !prof.LocalV6.IsValid() {
						prof.LocalV6 = addr
					}
				}
			case "dns":
				for _, item := range strings.Split(val, ",") {
					item = strings.TrimSpace(item)
					if item == "" {
						continue
					}
					addr, err := netip.ParseAddr(item)
					if err != nil {
						continue
					}
					if addr.Is4() {
						prof.DNSV4 = append(prof.DNSV4, addr)
					} else if addr.Is6() {
						prof.DNSV6 = append(prof.DNSV6, addr)
					}
				}
			case "mtu":
				if m, err := strconv.Atoi(val); err == nil && m >= 1200 && m <= 1500 {
					prof.MTU = m
				}
			}
		case "peer":
			switch key {
			case "publickey":
				h, err := wgKeyBase64ToHex(val)
				if err != nil {
					return nil, fmt.Errorf("invalid PublicKey: %w", err)
				}
				prof.PublicKeyHex = h
			case "endpoint":
				if val != "" {
					prof.Endpoint = val
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	if prof.PrivateKeyHex == "" {
		return nil, errors.New("missing PrivateKey in WireGuard profile")
	}
	if prof.PublicKeyHex == "" {
		h, err := wgKeyBase64ToHex(defaultWARPPubKey)
		if err != nil {
			return nil, err
		}
		prof.PublicKeyHex = h
	}
	if !prof.LocalV4.IsValid() {
		return nil, errors.New("missing IPv4 Address in WireGuard profile")
	}
	if len(prof.DNSV4) == 0 {
		prof.DNSV4 = []netip.Addr{
			netip.MustParseAddr("1.1.1.1"),
			netip.MustParseAddr("1.0.0.1"),
		}
	}
	if len(prof.DNSV6) == 0 {
		prof.DNSV6 = []netip.Addr{
			netip.MustParseAddr("2606:4700:4700::1111"),
			netip.MustParseAddr("2606:4700:4700::1001"),
		}
	}
	return prof, nil
}

func parseIPOrPrefix(s string) (netip.Addr, error) {
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Addr{}, err
		}
		return p.Addr(), nil
	}
	return netip.ParseAddr(s)
}

func wgKeyBase64ToHex(b64 string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return "", err
	}
	if len(raw) != 32 {
		return "", fmt.Errorf("expected 32-byte key, got %d", len(raw))
	}
	return hex.EncodeToString(raw), nil
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
