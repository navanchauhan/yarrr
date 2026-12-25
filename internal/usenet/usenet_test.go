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

func TestMultipartYEncPCRC32AndGlobalConnCap_ADV14(t *testing.T) {
	srvTLS, cliTLS := selfSignedTLSConfig(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatalf("tls listen: %v", err)
	}
	defer ln.Close()

	full := append(bytes.Repeat([]byte("PART-ONE-BYTES-"), 1024), bytes.Repeat([]byte("PART-TWO-BYTES-"), 1024)...)
	mid := int64(len(full) / 2)
	articles := map[string][]byte{
		"mp-seg1@newsdemon.twin": usenet.EncodeYEncPart("Harry.Potter.S01E01.mkv", full, 1, 2, 1, mid),
		"mp-seg2@newsdemon.twin": usenet.EncodeYEncPart("Harry.Potter.S01E01.mkv", full, 2, 2, mid+1, int64(len(full))),
	}
	go func() { _ = usenet.ServeMockNNTP(ln, "newsuser", "newspass", articles) }()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	for _, ch := range portStr {
		port = port*10 + int(ch-'0')
	}

	nzbXML := `<?xml version="1.0" encoding="utf-8"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
  <file poster="test" subject="Harry Potter">
    <groups><group>alt.binaries.tv</group></groups>
    <segments>
      <segment bytes="15360" number="2">mp-seg2@newsdemon.twin</segment>
      <segment bytes="15360" number="1">mp-seg1@newsdemon.twin</segment>
    </segments>
  </file>
</nzb>`
	nzb, err := usenet.ParseNZB(strings.NewReader(nzbXML))
	if err != nil {
		t.Fatalf("parse nzb: %v", err)
	}

	// Global cap = 2 across 4 concurrent NZB downloads (verifies ADV-14 global semaphore + out-of-order WriteAt + pcrc32/crc32).
	client := usenet.NewClient(usenet.ServerSpec{
		Name: "NewsDemon-Twin", Host: host, Port: port, TLS: true, TLSConfig: cliTLS,
		MaxConnections: 2, Username: "newsuser", Password: "newspass",
	}, false, nil)

	errCh := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() {
			dest := t.TempDir()
			files, derr := client.DownloadNZB(context.Background(), nzb, dest)
			if derr != nil {
				errCh <- derr
				return
			}
			got, rerr := os.ReadFile(files[0])
			if rerr != nil {
				errCh <- rerr
				return
			}
			if !bytes.Equal(got, full) {
				errCh <- os.ErrInvalid
				return
			}
			errCh <- nil
		}()
	}
	for i := 0; i < 4; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent multipart NZB %d failed: %v", i, err)
		}
	}
	if active := client.ActiveConnections(); active != 0 {
		t.Fatalf("expected 0 leaked NNTP connections, got %d", active)
	}
}

func TestObfuscatedMultiFileNZBSubjectNames_ADV16(t *testing.T) {
	srvTLS, cliTLS := selfSignedTLSConfig(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatalf("tls listen: %v", err)
	}
	defer ln.Close()

	vol1 := bytes.Repeat([]byte("RAR-VOL-ONE-DATA-"), 1024)
	vol2 := bytes.Repeat([]byte("RAR-VOL-TWO-DATA-"), 1024)
	mid1 := int64(len(vol1) / 2)
	mid2 := int64(len(vol2) / 2)
	// Both RAR volumes share the EXACT SAME obfuscated yEnc name="tt49i0pr7xd1dqw"!
	articles := map[string][]byte{
		"obf-v1-p1@newsdemon.twin": usenet.EncodeYEncPart("tt49i0pr7xd1dqw", vol1, 1, 2, 1, mid1),
		"obf-v1-p2@newsdemon.twin": usenet.EncodeYEncPart("tt49i0pr7xd1dqw", vol1, 2, 2, mid1+1, int64(len(vol1))),
		"obf-v2-p1@newsdemon.twin": usenet.EncodeYEncPart("tt49i0pr7xd1dqw", vol2, 1, 2, 1, mid2),
		"obf-v2-p2@newsdemon.twin": usenet.EncodeYEncPart("tt49i0pr7xd1dqw", vol2, 2, 2, mid2+1, int64(len(vol2))),
	}
	go func() { _ = usenet.ServeMockNNTP(ln, "newsuser", "newspass", articles) }()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	for _, ch := range portStr {
		port = port*10 + int(ch-'0')
	}

	nzbXML := `<?xml version="1.0" encoding="utf-8"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
  <file poster="obf" subject="[1/2] - &quot;Harry.Potter.S01E01.part01.rar&quot; yEnc 17408 (1/2)">
    <groups><group>alt.binaries.tv</group></groups>
    <segments>
      <segment bytes="8704" number="1">obf-v1-p1@newsdemon.twin</segment>
      <segment bytes="8704" number="2">obf-v1-p2@newsdemon.twin</segment>
    </segments>
  </file>
  <file poster="obf" subject="[2/2] - &quot;Harry.Potter.S01E01.part02.rar&quot; yEnc 17408 (1/2)">
    <groups><group>alt.binaries.tv</group></groups>
    <segments>
      <segment bytes="8704" number="1">obf-v2-p1@newsdemon.twin</segment>
      <segment bytes="8704" number="2">obf-v2-p2@newsdemon.twin</segment>
    </segments>
  </file>
</nzb>`
	nzb, err := usenet.ParseNZB(strings.NewReader(nzbXML))
	if err != nil {
		t.Fatalf("parse nzb: %v", err)
	}
	client := usenet.NewClient(usenet.ServerSpec{
		Name: "NewsDemon-Twin", Host: host, Port: port, TLS: true, TLSConfig: cliTLS,
		MaxConnections: 8, Username: "newsuser", Password: "newspass",
	}, false, nil)

	dest := t.TempDir()
	files, err := client.DownloadNZB(context.Background(), nzb, dest)
	if err != nil {
		t.Fatalf("ADV-16 obfuscated multi-file NZB failed: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("expected 2 files, got %v", files)
	}
	got1, err := os.ReadFile(filepath.Join(dest, "Harry.Potter.S01E01.part01.rar"))
	if err != nil || !bytes.Equal(got1, vol1) {
		t.Fatalf("part01.rar mismatch: err=%v len=%d", err, len(got1))
	}
	got2, err := os.ReadFile(filepath.Join(dest, "Harry.Potter.S01E01.part02.rar"))
	if err != nil || !bytes.Equal(got2, vol2) {
		t.Fatalf("part02.rar mismatch: err=%v len=%d", err, len(got2))
	}
}
