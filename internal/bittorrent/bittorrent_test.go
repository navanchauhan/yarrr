package bittorrent_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/navanchauhan/yarrr/internal/airvpn"
	"github.com/navanchauhan/yarrr/internal/bittorrent"
)

func TestZeroDuplicationMoveAndSeedOverAirVPN(t *testing.T) {
	// Build a multi-file torrent with misaligned piece boundaries: [README.txt, Movie.mp4, Sample.mp4]
	readmeBytes := []byte("Uploaded by YTS - good citizen seeding test\n")
	movieBytes := bytes.Repeat([]byte("DUNE-PART-TWO-VIDEO-STREAM-0123456789-"), 3500) // ~133 KB
	sampleBytes := bytes.Repeat([]byte("SAMPLE-CLIP-"), 2000)                         // 24 KB

	meta, err := bittorrent.BuildMetaInfo("Dune.Part.Two.2024.1080p.YTS", "http://127.0.0.1/announce", 16384, []struct {
		RelPath string
		Data    []byte
	}{
		{"README.txt", readmeBytes},
		{"Dune.Part.Two.2024.1080p.BluRay.YTS.mp4", movieBytes},
		{"Sample.mp4", sampleBytes},
	})
	if err != nil {
		t.Fatalf("build metainfo: %v", err)
	}

	// Bring up AirVPN tunnel (loopback backend for offline test)
	vpnMgr := airvpn.NewManager(true, airvpn.WireGuardConfig{Endpoint: "127.0.0.1:51820"}, 0, nil,
		func(ctx context.Context, wg airvpn.WireGuardConfig, port int) (airvpn.TunnelBackend, error) {
			return airvpn.NewLoopbackBackend(), nil
		})
	if err := vpnMgr.Connect(context.Background()); err != nil {
		t.Fatalf("vpn connect: %v", err)
	}
	defer vpnMgr.DropTunnel()

	// Seed peer #1 starts with full torrent in its staging dir
	peer1Dir := t.TempDir()
	peer1Storage, err := bittorrent.NewRelocatingStorage(meta, peer1Dir)
	if err != nil {
		t.Fatal(err)
	}
	// Populate peer #1 pieces
	fullStream := append(append(append([]byte{}, readmeBytes...), movieBytes...), sampleBytes...)
	for p := range meta.Pieces {
		start := p * int(meta.PieceLength)
		end := start + int(meta.PieceLength)
		if end > len(fullStream) {
			end = len(fullStream)
		}
		if err := peer1Storage.WritePiece(p, fullStream[start:end]); err != nil {
			t.Fatalf("seed write piece %d: %v", p, err)
		}
	}
	seeder1 := bittorrent.NewEngine(vpnMgr)
	seeder1.RegisterTorrent(peer1Storage)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr1, err := seeder1.StartSeeder(ctx)
	if err != nil {
		t.Fatalf("start seeder1: %v", err)
	}

	// Yarrr client downloads torrent via AirVPN into stagingDir
	yarrrStaging := filepath.Join(t.TempDir(), "staging")
	yarrrStorage, err := bittorrent.NewRelocatingStorage(meta, yarrrStaging)
	if err != nil {
		t.Fatal(err)
	}
	yarrrBT := bittorrent.NewEngine(vpnMgr)
	if err := yarrrBT.DownloadFromPeer(ctx, addr1, yarrrStorage); err != nil {
		t.Fatalf("yarrr download from peer1: %v", err)
	}

	// Relocate ONLY the movie file (index 1) directly into Jellyfin library folder with ZERO video duplication!
	libMoviePath := filepath.Join(t.TempDir(), "movies", "Dune - Part Two (2024) [tmdbid-693134]", "Dune - Part Two (2024).mp4")
	partfilePath := filepath.Join(t.TempDir(), "partfiles", meta.InfoHashHex+".parts")
	maps, err := yarrrStorage.RelocateMediaAndKeepSeeding("dl-1", map[int]string{1: libMoviePath}, partfilePath)
	if err != nil {
		t.Fatalf("relocate media and keep seeding: %v", err)
	}
	if len(maps) != 3 {
		t.Fatalf("expected 3 file map entries, got %d", len(maps))
	}

	// Verify ZERO video duplication: staging movie file is GONE, library movie file is intact!
	if _, err := os.Stat(filepath.Join(yarrrStaging, "Dune.Part.Two.2024.1080p.BluRay.YTS.mp4")); !os.IsNotExist(err) {
		t.Fatalf("staging video file must NOT exist after zero-duplication relocation")
	}
	libGot, err := os.ReadFile(libMoviePath)
	if err != nil || !bytes.Equal(libGot, movieBytes) {
		t.Fatalf("library video content mismatch: err=%v len=%d", err, len(libGot))
	}

	// Verify 100% SHA-1 piece integrity across [relocated library file + compact .partfile]
	if err := yarrrStorage.VerifyAllPieces(); err != nil {
		t.Fatalf("piece verification after relocation failed: %v", err)
	}

	// Prove good-citizen seeding: Yarrr now seeds the ENTIRE torrent directly from the Jellyfin library file to peer #2!
	yarrrAddr, err := yarrrBT.StartSeeder(ctx)
	if err != nil {
		t.Fatalf("start yarrr relocated seeder: %v", err)
	}
	peer2Storage, err := bittorrent.NewRelocatingStorage(meta, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	peer2 := bittorrent.NewEngine(vpnMgr)
	if err := peer2.DownloadFromPeer(ctx, yarrrAddr, peer2Storage); err != nil {
		t.Fatalf("peer2 failed to download from Yarrr's relocated library seed: %v", err)
	}
	if yarrrBT.UploadedBytes() < int64(len(fullStream)) {
		t.Fatalf("expected Yarrr to upload full stream (%d bytes), uploaded %d", len(fullStream), yarrrBT.UploadedBytes())
	}

	// Drop AirVPN -> fail-closed prevents any further BitTorrent downloads!
	vpnMgr.DropTunnel()
	if err := peer2.DownloadFromPeer(ctx, yarrrAddr, peer2Storage); !errors.Is(err, airvpn.ErrVPNFailClosed) {
		t.Fatalf("expected ErrVPNFailClosed when AirVPN drops, got %v", err)
	}
}
