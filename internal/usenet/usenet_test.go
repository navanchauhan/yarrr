package usenet_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/navanchauhan/yarrr/internal/usenet"
)

func selfSignedTLSConfig(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	pool := x509.NewCertPool()
	parsed, _ := x509.ParseCertificate(der)
	pool.AddCert(parsed)
	return &tls.Config{Certificates: []tls.Certificate{cert}}, &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"}
}

func TestNNTPTLSMultiConnDownloadAndPAR2Repair(t *testing.T) {
	srvTLS, cliTLS := selfSignedTLSConfig(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatalf("tls listen: %v", err)
	}
	defer ln.Close()

	payloadA := bytes.Repeat([]byte("DUNE-PART-TWO-SEG1-"), 512)
	payloadB := bytes.Repeat([]byte("DUNE-PART-TWO-SEG2-"), 512)
	articles := map[string][]byte{
		"seg1@newsdemon.twin": usenet.EncodeYEnc("Dune.Part.Two.2024.1080p.mkv", payloadA),
		"seg2@newsdemon.twin": usenet.EncodeYEnc("Dune.Part.Two.2024.1080p.mkv", payloadB),
	}
	go func() { _ = usenet.ServeMockNNTP(ln, "newsuser", "newspass", articles) }()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	_, _ = os.Stat(host) // keep os import used below
	for _, ch := range portStr {
		port = port*10 + int(ch-'0')
	}

	nzbXML := `<?xml version="1.0" encoding="utf-8"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
  <file poster="test" subject="Dune">
    <groups><group>alt.binaries.movies</group></groups>
    <segments>
      <segment bytes="9728" number="1">seg1@newsdemon.twin</segment>
      <segment bytes="9728" number="2">seg2@newsdemon.twin</segment>
    </segments>
  </file>
</nzb>`
	nzb, err := usenet.ParseNZB(strings.NewReader(nzbXML))
	if err != nil {
		t.Fatalf("parse nzb: %v", err)
	}

	client := usenet.NewClient(usenet.ServerSpec{
		Name: "NewsDemon-Twin", Host: host, Port: port, TLS: true, TLSConfig: cliTLS,
		MaxConnections: 50, Username: "newsuser", Password: "newspass",
	}, false, nil)

	dest := t.TempDir()
	files, err := client.DownloadNZB(context.Background(), nzb, dest)
	if err != nil {
		t.Fatalf("download nzb: %v", err)
	}
	if len(files) != 1 || filepath.Base(files[0]) != "Dune.Part.Two.2024.1080p.mkv" {
		t.Fatalf("unexpected downloaded files: %v", files)
	}
	got, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	want := append(append([]byte{}, payloadA...), payloadB...)
	if !bytes.Equal(got, want) {
		t.Fatalf("assembled payload mismatch: got %d bytes want %d bytes", len(got), len(want))
	}

	// Verify route_usenet_via_vpn=true fails closed if VPN dialer is nil
	vpnClient := usenet.NewClient(usenet.ServerSpec{Host: host, Port: port, TLS: true}, true, nil)
	if _, err := vpnClient.DownloadNZB(context.Background(), nzb, t.TempDir()); err == nil {
		t.Fatalf("expected fail-closed error when route_usenet_via_vpn=true and VPN dialer nil")
	}

	// Verify PAR2 block repair on 1 corrupted block and rejection on 2 corrupted blocks
	ps := usenet.BuildParitySet(want, 4096)
	damaged := append([]byte{}, want...)
	damaged[100] ^= 0xFF
	repaired, fixed, err := usenet.VerifyAndRepair(damaged, ps)
	if err != nil || fixed != 1 || !bytes.Equal(repaired, want) {
		t.Fatalf("PAR2 repair failed: err=%v fixed=%d", err, fixed)
	}
	damaged[5000] ^= 0xFF
	if _, _, err := usenet.VerifyAndRepair(damaged, ps); err == nil {
		t.Fatalf("expected par2_unrepairable for 2 damaged blocks with 1 parity block")
	}
}
