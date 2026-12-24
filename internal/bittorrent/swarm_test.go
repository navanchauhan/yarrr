package bittorrent_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/navanchauhan/yarrr/internal/airvpn"
	"github.com/navanchauhan/yarrr/internal/bittorrent"
)

func buildAnacrolixTorrent(t *testing.T, srcDir string, files map[string][]byte) []byte {
	t.Helper()
	for rel, data := range files {
		p := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	info := metainfo.Info{PieceLength: 16384}
	if err := info.BuildFromFilePath(srcDir); err != nil {
		t.Fatal(err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{InfoBytes: infoBytes}
	var buf bytes.Buffer
	if err := mi.Write(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAnacrolixSwarmOverAirVPNZeroDupMoveAndSeed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	movieBytes := bytes.Repeat([]byte("DUNE-ANACROLIX-VIDEO-"), 4000) // ~84 KB
	readmeBytes := []byte("Good citizen seeding README\n")
	sampleBytes := bytes.Repeat([]byte("SAMPLE-"), 2500)

	seedSrcDir := filepath.Join(t.TempDir(), "Dune.2021.1080p.YTS")
	miBytes := buildAnacrolixTorrent(t, seedSrcDir, map[string][]byte{
		"README.txt":  readmeBytes,
		"Dune.mp4":    movieBytes,
		"Sample.mp4":  sampleBytes,
	})

	vpnMgr := airvpn.NewManager(true, airvpn.WireGuardConfig{Endpoint: "127.0.0.1:51820"}, 0, nil,
		func(_ context.Context, _ airvpn.WireGuardConfig, _ int) (airvpn.TunnelBackend, error) {
			return airvpn.NewLoopbackBackend(), nil
		})
	if err := vpnMgr.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer vpnMgr.DropTunnel()

	// Seed peer #1 (standard anacrolix client seeding from seedSrcDir's parent)
	seedCfg := torrent.NewDefaultClientConfig()
	seedCfg.DataDir = filepath.Dir(seedSrcDir)
	seedCfg.Seed = true
	seedCfg.NoDHT = true
	seedCfg.DisableUTP = true
	seedCfg.NoDefaultPortForwarding = true
	seedCfg.DisableWebtorrent = true
	seedCfg.DisableIPv6 = true
	seedCfg.SetListenAddr("127.0.0.1:0")
	seedClient, err := torrent.NewClient(seedCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer seedClient.Close()

	mi, err := metainfo.Load(bytes.NewReader(miBytes))
	if err != nil {
		t.Fatal(err)
	}
	seedT, err := seedClient.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	<-seedT.GotInfo()
	seedT.VerifyData()

	// Serve .torrent file over localhost HTTP
	torrentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(miBytes)
	}))
	defer torrentSrv.Close()

	// Yarrr SwarmClient strictly bound to AirVPN transport + SwarmRelocatingStorage
	yarrrStaging := filepath.Join(t.TempDir(), "staging")
	swarm, err := bittorrent.NewSwarmClient(ctx, vpnMgr, bittorrent.SwarmOptions{
		StagingDir: yarrrStaging, DisableDHT: true,
	})
	if err != nil {
		t.Fatalf("NewSwarmClient: %v", err)
	}
	defer swarm.Close()

	yarrrT, err := swarm.AddSource(ctx, torrentSrv.URL+"/dune.torrent")
	if err != nil {
		t.Fatalf("AddSource: %v", err)
	}
	<-yarrrT.GotInfo()
	yarrrT.AddPeers([]torrent.PeerInfo{{Addr: seedClient.ListenAddrs()[0]}})
	yarrrT.DownloadAll()

	for yarrrT.BytesCompleted() < yarrrT.Length() {
		if ctx.Err() != nil {
			t.Fatalf("timed out downloading from seed1 (%d/%d)", yarrrT.BytesCompleted(), yarrrT.Length())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Locate Dune.mp4 index and relocate directly into Jellyfin library with ZERO video duplication!
	duneIdx := -1
	for i, f := range yarrrT.Info().UpvertedFiles() {
		if filepath.Base(f.DisplayPath(yarrrT.Info())) == "Dune.mp4" {
			duneIdx = i
		}
	}
	if duneIdx < 0 {
		t.Fatalf("Dune.mp4 not found in torrent")
	}

	libPath := filepath.Join(t.TempDir(), "movies", "Dune (2021) [tmdbid-438631]", "Dune (2021).mp4")
	partPath := filepath.Join(t.TempDir(), "partfiles", yarrrT.InfoHash().HexString()+".parts")
	maps, err := swarm.RelocateAndKeepSeeding(yarrrT.InfoHash().HexString(), "dl-swarm-1", map[int]string{duneIdx: libPath}, partPath)
	if err != nil {
		t.Fatalf("RelocateAndKeepSeeding: %v", err)
	}
	if len(maps) != 3 {
		t.Fatalf("expected 3 file map entries, got %d", len(maps))
	}

	// Verify staging is empty (0 duplicate video bytes!) and library file matches 100%
	if _, err := os.Stat(filepath.Join(yarrrStaging, yarrrT.InfoHash().HexString())); !os.IsNotExist(err) {
		t.Fatalf("staging dir must be removed after zero-duplication relocation")
	}
	gotMovie, err := os.ReadFile(libPath)
	if err != nil || !bytes.Equal(gotMovie, movieBytes) {
		t.Fatalf("library movie mismatch: err=%v len=%d", err, len(gotMovie))
	}

	// Close seed1 and prove Yarrr's anacrolix swarm STILL seeds 100% of pieces directly from the moved library file to peer2!
	seedClient.Close()

	peer2Cfg := torrent.NewDefaultClientConfig()
	peer2Cfg.DataDir = t.TempDir()
	peer2Cfg.NoDHT = true
	peer2Cfg.DisableUTP = true
	peer2Cfg.NoDefaultPortForwarding = true
	peer2Cfg.DisableWebtorrent = true
	peer2Cfg.DisableIPv6 = true
	peer2Cfg.SetListenAddr("127.0.0.1:0")
	peer2, err := torrent.NewClient(peer2Cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer peer2.Close()

	p2T, err := peer2.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	<-p2T.GotInfo()
	p2T.AddPeers([]torrent.PeerInfo{{Addr: addrFromString(swarm.ListenAddr())}})
	p2T.DownloadAll()

	for p2T.BytesCompleted() < p2T.Length() {
		if ctx.Err() != nil {
			t.Fatalf("peer2 timed out downloading from Yarrr's relocated library seed (%d/%d)", p2T.BytesCompleted(), p2T.Length())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type strAddr string

func (a strAddr) String() string { return string(a) }
func addrFromString(s string) strAddr { return strAddr(s) }
