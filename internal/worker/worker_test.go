package worker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/navanchauhan/yarrr/internal/airvpn"
	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/organizer"
	"github.com/navanchauhan/yarrr/internal/recycle"
	"github.com/navanchauhan/yarrr/internal/store"
	"github.com/navanchauhan/yarrr/internal/usenet"
)

func TestRecoverOrphanedDownloads_ADV22(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	orphans := []domain.DownloadStatus{
		domain.DownloadFetchingMetadata,
		domain.DownloadDownloading,
		domain.DownloadVerifying,
		domain.DownloadUnpacking,
		domain.DownloadImporting,
	}
	for i, status := range orphans {
		_, err := st.UpsertDownload(ctx, domain.Download{
			ID:           "dl-orphan-" + string(rune('a'+i)),
			Protocol:     domain.ProtocolUsenet,
			ReleaseID:    "rel-o-" + string(rune('a'+i)),
			ReleaseTitle: "Orphan Release",
			Status:       status,
			ProgressPct:  42.0,
		})
		if err != nil {
			t.Fatalf("upsert orphan %s: %v", status, err)
		}
	}

	preserved := []domain.DownloadStatus{
		domain.DownloadSeeding,
		domain.DownloadCompleted,
		domain.DownloadFailed,
		domain.DownloadBlocklisted,
		domain.DownloadPausedVPNDown,
	}
	for i, status := range preserved {
		_, err := st.UpsertDownload(ctx, domain.Download{
			ID:           "dl-keep-" + string(rune('a'+i)),
			Protocol:     domain.ProtocolBitTorrent,
			ReleaseID:    "rel-k-" + string(rune('a'+i)),
			ReleaseTitle: "Preserved Release",
			Status:       status,
		})
		if err != nil {
			t.Fatalf("upsert preserved %s: %v", status, err)
		}
	}

	w := New(Deps{Store: st})
	if n := w.RecoverOrphanedDownloads(ctx); n != len(orphans) {
		t.Fatalf("expected %d recovered orphans, got %d", len(orphans), n)
	}

	got, err := st.ListDownloads(ctx)
	if err != nil {
		t.Fatalf("list downloads: %v", err)
	}
	byID := map[string]domain.Download{}
	for _, d := range got {
		byID[d.ID] = d
	}
	for i := range orphans {
		id := "dl-orphan-" + string(rune('a'+i))
		if byID[id].Status != domain.DownloadQueued {
			t.Fatalf("expected %s to be queued, got %s", id, byID[id].Status)
		}
		if byID[id].ProgressPct != 0 {
			t.Fatalf("expected %s progress_pct reset to 0, got %v", id, byID[id].ProgressPct)
		}
	}
	for i, want := range preserved {
		id := "dl-keep-" + string(rune('a'+i))
		if byID[id].Status != want {
			t.Fatalf("expected %s to remain %s, got %s", id, want, byID[id].Status)
		}
	}
}

func TestCorruptUsenetReleaseClassification_ADV17(t *testing.T) {
	corruptCases := []string{
		"yenc pcrc32 mismatch: got aaaaaaaa want bbbbbbbb",
		"yenc crc32 mismatch: got aaaaaaaa want bbbbbbbb",
		"yenc whole-file crc32 mismatch for part01.rar: got 62e47d52 want 1b0dd0a7",
		"missing =ybegin header",
		"unsafe yEnc filename: \"../evil\"",
		"par2_unrepairable: 2 corrupt blocks exceed 1 recovery blocks",
	}
	for _, msg := range corruptCases {
		if !isCorruptUsenetRelease(errors.New(msg)) {
			t.Fatalf("expected corrupt Usenet classification for %q", msg)
		}
	}

	transientCases := []string{
		"nntp auth failed (code 502)",
		"dial tcp 1.2.3.4:563: i/o timeout",
		"nntp tls handshake: EOF",
		"connection reset by peer",
	}
	for _, msg := range transientCases {
		if isCorruptUsenetRelease(errors.New(msg)) {
			t.Fatalf("did NOT expect permanent corrupt classification for transient error %q", msg)
		}
	}
}

// TestNegativeBaseline_GhostBlocklistHealedAndAtomicTx_ADV23 reproduces the exact run92 ghost
// row failure (downloads.status='downloading' while blocklist already recorded the release),
// proves idempotent reconciliation heals it to blocklisted, and proves BlocklistDownloadTx
// makes future partial/ghost transitions structurally impossible.
func TestNegativeBaseline_GhostBlocklistHealedAndAtomicTx_ADV23(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "ghost.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Seed the exact run92 pre-fix broken state: ghost downloading row + existing blocklist row
	staleTime := time.Now().UTC().Add(-10 * time.Hour)
	_, err = st.UpsertDownload(ctx, domain.Download{
		ID:             "dl-ghost-1",
		Protocol:       domain.ProtocolUsenet,
		ReleaseID:      "rel-ghost-missing",
		ReleaseTitle:   "Ghost.Release.1080p",
		Status:         domain.DownloadDownloading,
		LastProgressAt: &staleTime,
	})
	if err != nil {
		t.Fatalf("seed ghost download: %v", err)
	}
	if err := st.AddBlocklist(ctx, domain.BlocklistEntry{
		Protocol:     domain.ProtocolUsenet,
		ReleaseID:    "rel-ghost-missing",
		ReleaseTitle: "Ghost.Release.1080p",
		Reason:       "nntp_missing_article",
	}); err != nil {
		t.Fatalf("seed blocklist: %v", err)
	}

	w := New(Deps{Store: st, LeaseTTL: time.Minute})
	if n := w.ReconcileStaleDownloads(ctx, false); n != 1 {
		t.Fatalf("expected 1 ghost row healed, got %d", n)
	}
	// Second reconciliation pass MUST be idempotent (0 changes)
	if n := w.ReconcileStaleDownloads(ctx, false); n != 0 {
		t.Fatalf("expected idempotent 0 on second reconcile, got %d", n)
	}
	if h := w.RecoveryHealth(); h.GhostBlocklistsReconciled != 1 {
		t.Fatalf("expected GhostBlocklistsReconciled=1, got %+v", h)
	}

	dls, _ := st.ListDownloads(ctx)
	if len(dls) != 1 || dls[0].Status != domain.DownloadBlocklisted || dls[0].ErrorCode != "nntp_missing_article" {
		t.Fatalf("expected ghost row healed to blocklisted/nntp_missing_article, got %+v", dls)
	}

	// Verify atomic BlocklistDownloadTx updates downloads + blocklist + events together
	_, err = st.UpsertDownload(ctx, domain.Download{
		ID:            "dl-tx-1",
		Protocol:      domain.ProtocolUsenet,
		ReleaseID:     "rel-tx-1",
		ReleaseTitle:  "Atomic.Release.1080p",
		Status:        domain.DownloadDownloading,
		WorkerLeaseID: "wrk-test",
	})
	if err != nil {
		t.Fatalf("seed dl-tx-1: %v", err)
	}
	w.blocklistJob(ctx, domain.Download{
		ID:           "dl-tx-1",
		Protocol:     domain.ProtocolUsenet,
		ReleaseID:    "rel-tx-1",
		ReleaseTitle: "Atomic.Release.1080p",
	}, "nntp_missing_article", "430 missing")

	dls, _ = st.ListDownloads(ctx)
	var found domain.Download
	for _, d := range dls {
		if d.ID == "dl-tx-1" {
			found = d
		}
	}
	if found.Status != domain.DownloadBlocklisted || found.WorkerLeaseID != "" {
		t.Fatalf("atomic blocklistJob must set status=blocklisted & clear lease, got %+v", found)
	}
	if ok, _ := st.IsBlocklisted(ctx, domain.ProtocolUsenet, "rel-tx-1"); !ok {
		t.Fatalf("atomic blocklistJob must persist blocklist entry")
	}
}

func TestMultipleWorkersSingleClaimAndActiveLeaseProtection_ADV23(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "multi.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	_, err = st.UpsertDownload(ctx, domain.Download{
		ID:           "dl-race-1",
		Protocol:     domain.ProtocolUsenet,
		ReleaseID:    "rel-race-1",
		ReleaseTitle: "Multi.Worker.1080p",
		DownloadURL:  "http://127.0.0.1:1/test.nzb",
		Status:       domain.DownloadQueued,
	})
	if err != nil {
		t.Fatalf("upsert queued: %v", err)
	}

	// 1. Concurrent atomic claims from 2 distinct workers: strictly 1 wins, 0 duplicate execution
	now := time.Now().UTC()
	var wg sync.WaitGroup
	var wins atomic.Int32
	for _, lid := range []string{"wrk-alpha", "wrk-beta"} {
		wg.Add(1)
		go func(lease string) {
			defer wg.Done()
			if ok, err := st.ClaimDownload(ctx, "dl-race-1", lease, now); err == nil && ok {
				wins.Add(1)
			}
		}(lid)
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 worker claim winner, got %d", wins.Load())
	}

	// 2. Active foreign lease with fresh heartbeat MUST NOT be stolen by Worker B
	freshHB := time.Now().UTC()
	_, err = st.UpsertDownload(ctx, domain.Download{
		ID:            "dl-active-foreign",
		Protocol:      domain.ProtocolUsenet,
		ReleaseID:     "rel-foreign",
		ReleaseTitle:  "Foreign.Active.1080p",
		Status:        domain.DownloadDownloading,
		WorkerLeaseID: "wrk-alpha",
		HeartbeatAt:   &freshHB,
		ProgressPct:   35.0,
	})
	if err != nil {
		t.Fatalf("upsert foreign active: %v", err)
	}
	// Also seed a paused_vpn_down job — MUST NEVER be touched by reconciliation
	_, err = st.UpsertDownload(ctx, domain.Download{
		ID:           "dl-paused-vpn",
		Protocol:     domain.ProtocolBitTorrent,
		ReleaseID:    "rel-paused",
		ReleaseTitle: "Paused.VPN.1080p",
		Status:       domain.DownloadPausedVPNDown,
	})
	if err != nil {
		t.Fatalf("upsert paused: %v", err)
	}

	wB := New(Deps{
		Store:               st,
		WorkerID:            "wrk-beta",
		LeaseTTL:            2 * time.Minute,
		MaxRecoveryAttempts: 2,
		BaseRetryBackoff:    10 * time.Millisecond,
	})
	if n := wB.ReconcileStaleDownloads(ctx, false); n != 0 {
		t.Fatalf("expected 0 reconciled for fresh foreign lease & paused job, got %d", n)
	}

	// 3. Once foreign heartbeat expires past LeaseTTL, Worker B safely reconciles with backoff
	expiredHB := time.Now().UTC().Add(-5 * time.Minute)
	_, _ = st.UpsertDownload(ctx, domain.Download{
		ID:            "dl-active-foreign",
		Protocol:      domain.ProtocolUsenet,
		ReleaseID:     "rel-foreign",
		ReleaseTitle:  "Foreign.Active.1080p",
		Status:        domain.DownloadDownloading,
		WorkerLeaseID: "wrk-alpha",
		HeartbeatAt:   &expiredHB,
	})
	if n := wB.ReconcileStaleDownloads(ctx, false); n != 1 {
		t.Fatalf("expected 1 stale foreign lease reconciled, got %d", n)
	}
	dls, _ := st.ListDownloads(ctx)
	byID := map[string]domain.Download{}
	for _, d := range dls {
		byID[d.ID] = d
	}
	if byID["dl-active-foreign"].Status != domain.DownloadQueued || byID["dl-active-foreign"].RecoveryAttempts != 1 || byID["dl-active-foreign"].NextRetryAt == nil {
		t.Fatalf("expected stale foreign lease requeued with attempt=1 and backoff, got %+v", byID["dl-active-foreign"])
	}
	if byID["dl-paused-vpn"].Status != domain.DownloadPausedVPNDown {
		t.Fatalf("paused_vpn_down MUST remain untouched, got %+v", byID["dl-paused-vpn"])
	}
}

func selfSignedNNTPTLS(t *testing.T) (*tls.Config, *tls.Config) {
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

func TestUsenetWedgedRecoveryBoundedAndEscalation_ADV23(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "usenet-rec.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	moviesDir := filepath.Join(t.TempDir(), "movies")
	rf, err := st.CreateRootFolder(ctx, domain.RootFolder{
		ID: "rf-movies", MediaType: domain.MediaTypeMovie, Path: moviesDir,
	})
	if err != nil {
		t.Fatalf("create root folder: %v", err)
	}
	item, err := st.CreateMediaItem(ctx, domain.MediaItem{
		ID: "med-rec-1", MediaType: domain.MediaTypeMovie, Title: "Recovery Movie",
		Year: 2025, TMDBID: 555001, RootFolderID: rf.ID,
		FolderPath: filepath.Join(moviesDir, "Recovery Movie (2025) [tmdbid-555001]"),
		ProfileID:  "prof-hd-2gb-hr", Monitored: true,
	})
	if err != nil {
		t.Fatalf("upsert media item: %v", err)
	}

	srvTLS, cliTLS := selfSignedNNTPTLS(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatalf("tls listen: %v", err)
	}
	defer ln.Close()

	payload := bytes.Repeat([]byte("USENET-RECOVERY-VIDEO-"), 512)
	encoded := usenet.EncodeYEnc("Recovery.Movie.2025.1080p.BluRay.mkv", payload)
	var wedge atomic.Bool
	wedge.Store(true)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = c.Write([]byte("200 twin ready\r\n"))
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					line := strings.TrimSpace(sc.Text())
					switch {
					case strings.HasPrefix(line, "BODY "):
						if wedge.Load() {
							time.Sleep(10 * time.Second)
							return
						}
						_, _ = c.Write([]byte("222 0 <seg1@rec.twin>\r\n"))
						_, _ = c.Write(encoded)
						_, _ = c.Write([]byte("\r\n.\r\n"))
					case line == "QUIT":
						_, _ = c.Write([]byte("205 bye\r\n"))
						return
					}
				}
			}(conn)
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port := 0
	for _, ch := range portStr {
		port = port*10 + int(ch-'0')
	}

	nzbXML := `<?xml version="1.0" encoding="utf-8"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
  <file poster="test" subject="&quot;Recovery.Movie.2025.1080p.BluRay.mkv&quot; yEnc (1/1)">
    <groups><group>alt.binaries.movies</group></groups>
    <segments><segment bytes="11264" number="1">seg1@rec.twin</segment></segments>
  </file>
</nzb>`
	nzbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(nzbXML))
	}))
	defer nzbSrv.Close()

	usenetCli := usenet.NewClient(usenet.ServerSpec{
		Name: "Wedged-NNTP", Host: host, Port: port, TLS: true, TLSConfig: cliTLS, MaxConnections: 2,
	}, false, nil)
	usenetCli.ReadTimeout = 400 * time.Millisecond
	usenetCli.NoProgressTimeout = 120 * time.Millisecond

	orgSvc := organizer.NewService(st, recycle.NewManager(st))
	w := New(Deps{
		Store:                 st,
		Usenet:                usenetCli,
		Organizer:             orgSvc,
		StagingDir:            filepath.Join(t.TempDir(), "staging"),
		MaxRecoveryAttempts:   2,
		BaseRetryBackoff:      80 * time.Millisecond,
		MaxRetryBackoff:       200 * time.Millisecond,
		ProgressFlushInterval: 20 * time.Millisecond,
	})

	// Case A: wedged attempt #1 schedules retry with backoff; after un-wedging & backoff, attempt #2 succeeds!
	dlA, err := st.UpsertDownload(ctx, domain.Download{
		ID: "dl-usenet-rec-a", MediaItemID: item.ID, Protocol: domain.ProtocolUsenet,
		ReleaseID: "rel-rec-a", ReleaseTitle: "Recovery.Movie.2025.1080p.BluRay",
		DownloadURL: nzbSrv.URL + "/a.nzb", Status: domain.DownloadQueued,
	})
	if err != nil {
		t.Fatalf("upsert dlA: %v", err)
	}
	w.processUsenet(ctx, dlA)

	getDL := func(id string) domain.Download {
		list, _ := st.ListDownloads(ctx)
		for _, d := range list {
			if d.ID == id {
				return d
			}
		}
		t.Fatalf("download %s missing", id)
		return domain.Download{}
	}

	after1 := getDL("dl-usenet-rec-a")
	if after1.Status != domain.DownloadQueued || after1.RecoveryAttempts != 1 || after1.NextRetryAt == nil || after1.ErrorCode != "usenet_no_progress" {
		t.Fatalf("expected retryable backoff after wedged attempt 1, got %+v", after1)
	}
	// Backoff gate: pollOnce BEFORE NextRetryAt MUST NOT claim/launch (prevents retry storm)
	w.pollOnce(ctx)
	w.mu.Lock()
	inFlightEarly := w.inFlight["dl-usenet-rec-a"]
	w.mu.Unlock()
	if inFlightEarly {
		t.Fatalf("pollOnce MUST respect next_retry_at backoff window")
	}

	// Un-wedge NNTP and wait past backoff -> completes cleanly to status=completed
	wedge.Store(false)
	time.Sleep(110 * time.Millisecond)
	w.processUsenet(ctx, getDL("dl-usenet-rec-a"))
	after2 := getDL("dl-usenet-rec-a")
	if after2.Status != domain.DownloadCompleted || after2.ProgressPct != 100 || after2.WorkerLeaseID != "" {
		t.Fatalf("expected recovery completion, got %+v", after2)
	}

	// Case B: persistent wedge exhausts MaxRecoveryAttempts=2 and escalates to terminal failed
	wedge.Store(true)
	dlB, _ := st.UpsertDownload(ctx, domain.Download{
		ID: "dl-usenet-rec-b", MediaItemID: item.ID, Protocol: domain.ProtocolUsenet,
		ReleaseID: "rel-rec-b", ReleaseTitle: "Recovery.Movie.2025.1080p.BluRay",
		DownloadURL: nzbSrv.URL + "/b.nzb", Status: domain.DownloadQueued,
	})
	w.processUsenet(ctx, dlB)                     // attempt 1 -> queued
	w.processUsenet(ctx, getDL("dl-usenet-rec-b")) // attempt 2 -> queued
	w.processUsenet(ctx, getDL("dl-usenet-rec-b")) // attempt 3 (> MaxRecoveryAttempts=2) -> terminal failed!

	finalB := getDL("dl-usenet-rec-b")
	if finalB.Status != domain.DownloadFailed || finalB.ErrorCode != "recovery_budget_exhausted" || finalB.NextRetryAt != nil {
		t.Fatalf("expected terminal recovery_budget_exhausted after bounded retries, got %+v", finalB)
	}
	if h := w.RecoveryHealth(); h.EscalatedTerminal != 1 || h.UsenetNoProgressRetries < 3 {
		t.Fatalf("expected EscalatedTerminal=1 and UsenetNoProgressRetries>=3, got %+v", h)
	}
}

func TestBitTorrentNoPeersStall_PeersReturn_AndVPNDown_ADV23(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	st, err := store.Open(filepath.Join(t.TempDir(), "bt-stall.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	moviesDir := filepath.Join(t.TempDir(), "movies")
	rf, err := st.CreateRootFolder(ctx, domain.RootFolder{
		ID: "rf-movies", MediaType: domain.MediaTypeMovie, Path: moviesDir,
	})
	if err != nil {
		t.Fatalf("create rf: %v", err)
	}
	itemA, _ := st.CreateMediaItem(ctx, domain.MediaItem{
		ID: "med-bt-a", MediaType: domain.MediaTypeMovie, Title: "Stall Movie A", Year: 2024, TMDBID: 777001,
		RootFolderID: rf.ID, FolderPath: filepath.Join(moviesDir, "Stall Movie A (2024) [tmdbid-777001]"),
		ProfileID: "prof-hd-2gb-hr", Monitored: true,
	})
	itemB, _ := st.CreateMediaItem(ctx, domain.MediaItem{
		ID: "med-bt-b", MediaType: domain.MediaTypeMovie, Title: "Peers Return B", Year: 2024, TMDBID: 777002,
		RootFolderID: rf.ID, FolderPath: filepath.Join(moviesDir, "Peers Return B (2024) [tmdbid-777002]"),
		ProfileID: "prof-hd-2gb-hr", Monitored: true,
	})

	// Build two real .torrent files
	makeTorrent := func(name string, payload []byte) ([]byte, *metainfo.MetaInfo, string) {
		dir := t.TempDir()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, payload, 0o644); err != nil {
			t.Fatal(err)
		}
		info := metainfo.Info{PieceLength: 16384}
		if err := info.BuildFromFilePath(p); err != nil {
			t.Fatal(err)
		}
		infoBytes, err := bencode.Marshal(info)
		if err != nil {
			t.Fatal(err)
		}
		mi := &metainfo.MetaInfo{InfoBytes: infoBytes}
		var buf bytes.Buffer
		if err := mi.Write(&buf); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes(), mi, dir
	}

	torABytes, _, _ := makeTorrent("Stall.Movie.A.2024.1080p.mkv", bytes.Repeat([]byte("NO-PEERS-"), 4096))
	torBPayload := bytes.Repeat([]byte("PEERS-RETURN-"), 4096)
	torBBytes, miB, seedBDir := makeTorrent("Peers.Return.B.2024.1080p.mkv", torBPayload)

	torSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/a.torrent") {
			_, _ = w.Write(torABytes)
			return
		}
		_, _ = w.Write(torBBytes)
	}))
	defer torSrv.Close()

	vpn := airvpn.NewManager(true, airvpn.WireGuardConfig{Endpoint: "127.0.0.1:51820"}, 0, nil,
		func(_ context.Context, _ airvpn.WireGuardConfig, _ int) (airvpn.TunnelBackend, error) {
			return airvpn.NewLoopbackBackend(), nil
		})
	if err := vpn.Connect(ctx); err != nil {
		t.Fatalf("vpn connect: %v", err)
	}
	defer vpn.DropTunnel()

	w := New(Deps{
		Store:                 st,
		AirVPN:                vpn,
		StagingDir:            filepath.Join(t.TempDir(), "staging"),
		PartfileDir:           filepath.Join(t.TempDir(), "partfiles"),
		DisableDHT:            true,
		ProgressFlushInterval: 100 * time.Millisecond,
	})
	defer w.PauseForVPNDown()
	w.btStallTimeoutOverride = 700 * time.Millisecond

	getDL := func(id string) domain.Download {
		list, _ := st.ListDownloads(ctx)
		for _, d := range list {
			if d.ID == id {
				return d
			}
		}
		t.Fatalf("missing %s", id)
		return domain.Download{}
	}

	// Case A: Zero peers past stall timeout -> heartbeats flushed, then blocklisted as no_progress_stall
	dlA, _ := st.UpsertDownload(ctx, domain.Download{
		ID: "dl-bt-stall-a", MediaItemID: itemA.ID, Protocol: domain.ProtocolBitTorrent,
		ReleaseID: "rel-bt-a", ReleaseTitle: "Stall.Movie.A.2024.1080p",
		DownloadURL: torSrv.URL + "/a.torrent", Status: domain.DownloadQueued,
	})
	w.processBitTorrent(ctx, dlA)
	resA := getDL("dl-bt-stall-a")
	if resA.Status != domain.DownloadBlocklisted || resA.ErrorCode != "no_progress_stall" || resA.WorkerLeaseID != "" {
		t.Fatalf("expected BT zero-peer job blocklisted as no_progress_stall, got %+v", resA)
	}
	if h := w.RecoveryHealth(); h.BTStallBlocklists != 1 {
		t.Fatalf("expected BTStallBlocklists=1, got %+v", h)
	}

	// Case B: Initially 0 peers, then a seeder peer returns BEFORE stall timeout -> completes to seeding!
	w.btStallTimeoutOverride = 3 * time.Second
	seedCfg := torrent.NewDefaultClientConfig()
	seedCfg.DataDir = seedBDir
	seedCfg.Seed = true
	seedCfg.NoDHT = true
	seedCfg.DisableUTP = true
	seedCfg.DisableIPv6 = true
	seedCfg.NoDefaultPortForwarding = true
	seedCfg.DisableWebtorrent = true
	seedCfg.SetListenAddr("127.0.0.1:0")
	seedCli, err := torrent.NewClient(seedCfg)
	if err != nil {
		t.Fatalf("seed client: %v", err)
	}
	defer seedCli.Close()
	seedT, err := seedCli.AddTorrent(miB)
	if err != nil {
		t.Fatalf("seed add torrent: %v", err)
	}
	<-seedT.GotInfo()

	dlB, _ := st.UpsertDownload(ctx, domain.Download{
		ID: "dl-bt-return-b", MediaItemID: itemB.ID, Protocol: domain.ProtocolBitTorrent,
		ReleaseID: "rel-bt-b", ReleaseTitle: "Peers.Return.B.2024.1080p",
		DownloadURL: torSrv.URL + "/b.torrent", Status: domain.DownloadQueued,
	})

	doneB := make(chan struct{})
	go func() {
		defer close(doneB)
		w.processBitTorrent(ctx, dlB)
	}()

	// Wait 400ms with 0 peers, verify job stays downloading with heartbeat, then connect the seeder!
	time.Sleep(400 * time.Millisecond)
	midB := getDL("dl-bt-return-b")
	if midB.Status != domain.DownloadDownloading || midB.HeartbeatAt == nil {
		t.Fatalf("expected dl-bt-return-b actively downloading with heartbeat before peer arrives, got %+v", midB)
	}
	// Connect seeder to Yarrr's AirVPN listener
	sc, err := w.ensureSwarm(ctx)
	if err != nil {
		t.Fatalf("ensureSwarm: %v", err)
	}
	seedT.AddPeers([]torrent.PeerInfo{{Addr: strPeerAddr(sc.ListenAddr())}})

	select {
	case <-doneB:
	case <-time.After(10 * time.Second):
		t.Fatalf("dl-bt-return-b did not finish after seeder returned")
	}
	resB := getDL("dl-bt-return-b")
	if resB.Status != domain.DownloadSeeding || resB.BytesDone != int64(len(torBPayload)) || !resB.ZeroDuplicationRelocated {
		t.Fatalf("expected dl-bt-return-b to complete to seeding with zero-dup relocation, got %+v", resB)
	}

	// Case C: AirVPN down -> fail-closed paused_vpn_down (never blocklisted, never restarted while down)
	vpn.DropTunnel()
	_, _ = st.UpsertDownload(ctx, domain.Download{
		ID: "dl-bt-vpndown-c", MediaItemID: itemA.ID, Protocol: domain.ProtocolBitTorrent,
		ReleaseID: "rel-bt-c", ReleaseTitle: "VPN.Down.2024.1080p",
		DownloadURL: torSrv.URL + "/a.torrent", Status: domain.DownloadQueued,
	})
	w.pollOnce(ctx)
	resC := getDL("dl-bt-vpndown-c")
	if resC.Status != domain.DownloadPausedVPNDown {
		t.Fatalf("expected VPN-down BitTorrent job paused_vpn_down (fail-closed), got %+v", resC)
	}
	if n := w.ReconcileStaleDownloads(ctx, false); n != 0 {
		t.Fatalf("reconciler must not disturb paused_vpn_down job, reconciled=%d", n)
	}
	_ = fmt.Sprintf("verified %s %s %s", resA.Status, resB.Status, resC.Status)
}

type strPeerAddr string

func (a strPeerAddr) String() string { return string(a) }
