package airvpn_test

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/navanchauhan/yarrr/internal/airvpn"
	"github.com/navanchauhan/yarrr/internal/domain"
)

func TestAirVPNFailClosedKillSwitchAndAPIServerDiscovery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"servers": [
				{"public_name":"Alpheratz","country_code":"US","health":"ok","currentload":62,"bw_max":10000,"latency_ms":22,"wg_endpoint":"127.0.0.1:51821"},
				{"public_name":"Kitalpha","country_code":"CA","health":"ok","currentload":14,"bw_max":20000,"latency_ms":18,"wg_endpoint":"127.0.0.1:51820"},
				{"public_name":"Mizar","country_code":"NL","health":"maintenance","currentload":5,"bw_max":20000,"latency_ms":10,"wg_endpoint":"127.0.0.1:51822"}
			],
			"forwarded_ports": [{"port":41234,"protocol":"tcp_udp","active":true}]
		}`))
	}))
	defer srv.Close()

	privKey := base64.StdEncoding.EncodeToString(make([]byte, 32))
	pubKey := base64.StdEncoding.EncodeToString(make([]byte, 32))
	wgRaw := "[Interface]\nPrivateKey = " + privKey + "\nAddress = 10.128.0.2/32\nDNS = 10.128.0.1\n[Peer]\nPublicKey = " + pubKey + "\nEndpoint = 127.0.0.1:51820\nAllowedIPs = 0.0.0.0/0\n"
	wgCfg, err := airvpn.ParseWireGuardConfig(wgRaw)
	if err != nil {
		t.Fatalf("parse wg config: %v", err)
	}
	if _, err := wgCfg.ToUAPI(); err != nil {
		t.Fatalf("to UAPI: %v", err)
	}
	if strings.Contains(wgCfg.RedactedSummary(), privKey) {
		t.Fatalf("RedactedSummary leaked private key!")
	}

	api := airvpn.NewAPIClient(srv.URL, "fixture-airvpn-key", srv.Client())
	mgr := airvpn.NewManager(true, wgCfg, 0, api, func(ctx context.Context, cfg airvpn.WireGuardConfig, port int) (airvpn.TunnelBackend, error) {
		return airvpn.NewLoopbackBackend(), nil
	})

	var pauseCalls atomic.Int32
	mgr.SetOnTunnelDown(func() { pauseCalls.Add(1) })

	// VPN-01: Tunnel disconnected -> fail-closed on Dial, Listen, and DNS Lookup!
	if _, err := mgr.DialContext(context.Background(), "tcp", "127.0.0.1:9999"); !errors.Is(err, airvpn.ErrVPNFailClosed) {
		t.Fatalf("expected ErrVPNFailClosed on dial when down, got %v", err)
	}
	if _, err := mgr.ListenTCP(context.Background()); !errors.Is(err, airvpn.ErrVPNFailClosed) {
		t.Fatalf("expected ErrVPNFailClosed on listen when down, got %v", err)
	}
	if _, err := mgr.LookupHost(context.Background(), "tracker.example"); !errors.Is(err, airvpn.ErrVPNFailClosed) {
		t.Fatalf("expected ErrVPNFailClosed on DNS lookup when down, got %v", err)
	}

	// VPN-03: AirVPN API auto-select picks Kitalpha + forwarded port 41234
	res, err := mgr.SelectBestServer(context.Background(), nil)
	if err != nil {
		t.Fatalf("select best server: %v", err)
	}
	if res.BestServer.PublicName != "Kitalpha" || res.ForwardedPort != 41234 {
		t.Fatalf("expected Kitalpha:41234, got %+v", res)
	}
	st := mgr.Status()
	if st.State != domain.AirVPNUp || !st.BitTorrentAllowed || st.ForwardedPort != 41234 {
		t.Fatalf("unexpected status after connect: %+v", st)
	}

	// Tunnel drop immediately halts BT and notifies pause callback
	mgr.DropTunnel()
	if mgr.IsAllowed() || pauseCalls.Load() < 2 {
		t.Fatalf("expected fail-closed after DropTunnel (allowed=%v pauses=%d)", mgr.IsAllowed(), pauseCalls.Load())
	}
}
