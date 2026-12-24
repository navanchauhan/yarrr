package airvpn

import (
	"bufio"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

type WireGuardConfig struct {
	PrivateKey          string
	Addresses           []string
	DNS                 []string
	MTU                 int
	PeerPublicKey       string
	PeerPresharedKey    string
	Endpoint            string
	AllowedIPs          []string
	PersistentKeepalive int
}

func ParseWireGuardConfigFile(path string) (WireGuardConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return WireGuardConfig{}, err
	}
	return ParseWireGuardConfig(string(raw))
}

func ParseWireGuardConfig(content string) (WireGuardConfig, error) {
	cfg := WireGuardConfig{MTU: 1320}
	section := ""
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		kv := strings.SplitN(line, "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(kv[0]))
		v := strings.TrimSpace(kv[1])
		switch section {
		case "interface":
			switch k {
			case "privatekey":
				cfg.PrivateKey = v
			case "address":
				cfg.Addresses = splitCSV(v)
			case "dns":
				cfg.DNS = splitCSV(v)
			case "mtu":
				if m, err := strconv.Atoi(v); err == nil && m > 0 {
					cfg.MTU = m
				}
			}
		case "peer":
			switch k {
			case "publickey":
				cfg.PeerPublicKey = v
			case "presharedkey":
				cfg.PeerPresharedKey = v
			case "endpoint":
				cfg.Endpoint = v
			case "allowedips":
				cfg.AllowedIPs = splitCSV(v)
			case "persistentkeepalive":
				cfg.PersistentKeepalive, _ = strconv.Atoi(v)
			}
		}
	}
	if cfg.PrivateKey == "" || cfg.PeerPublicKey == "" {
		return cfg, errors.New("wireguard config requires Interface.PrivateKey and Peer.PublicKey")
	}
	return cfg, nil
}

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	var out []string
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func b64KeyToHex(b64 string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return "", fmt.Errorf("decode wireguard key: %w", err)
	}
	if len(raw) != 32 {
		return "", fmt.Errorf("wireguard key must be 32 bytes, got %d", len(raw))
	}
	return hex.EncodeToString(raw), nil
}

// ToUAPI builds wireguard-go UAPI IPC configuration text (must never be logged!).
func (c WireGuardConfig) ToUAPI() (string, error) {
	privHex, err := b64KeyToHex(c.PrivateKey)
	if err != nil {
		return "", err
	}
	pubHex, err := b64KeyToHex(c.PeerPublicKey)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "private_key=%s\n", privHex)
	fmt.Fprintf(&b, "public_key=%s\n", pubHex)
	if c.PeerPresharedKey != "" {
		pskHex, err := b64KeyToHex(c.PeerPresharedKey)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "preshared_key=%s\n", pskHex)
	}
	if c.Endpoint != "" {
		fmt.Fprintf(&b, "endpoint=%s\n", c.Endpoint)
	}
	for _, ip := range c.AllowedIPs {
		fmt.Fprintf(&b, "allowed_ip=%s\n", ip)
	}
	if c.PersistentKeepalive > 0 {
		fmt.Fprintf(&b, "persistent_keepalive_interval=%d\n", c.PersistentKeepalive)
	}
	return b.String(), nil
}

// RedactedSummary safely describes WireGuard config without leaking keys (Hard Invariant #4).
func (c WireGuardConfig) RedactedSummary() string {
	return fmt.Sprintf("endpoint=%s addresses=%v dns=%v mtu=%d private_key=[REDACTED] preshared_key=[REDACTED]",
		c.Endpoint, c.Addresses, c.DNS, c.MTU)
}
