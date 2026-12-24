package bittorrent_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/navanchauhan/yarrr/internal/airvpn"
	"github.com/navanchauhan/yarrr/internal/bittorrent"
	"github.com/navanchauhan/yarrr/internal/domain"
)

func TestForeignTorrentAdoptionSHA1AndLiveSeeding(t *testing.T) {
	tmp := t.TempDir()
	qbitRoot := filepath.Join(tmp, "qbit-data")
	torrentDir := filepath.Join(qbitRoot, "Juno.2007.1080p.BluRay.YTS")
	if err := os.MkdirAll(torrentDir, 0o755); err != nil {
		t.Fatal(err)
	}

	readmeBytes := []byte("YTS Release Notes — boundary piece bytes\n")
	videoBytes := bytes.Repeat([]byte("JUNO-2007-1080P-LIBRARY-VIDEO-PAYLOAD-"), 3000) // ~114 KB across multiple 16 KB pieces
	sampleBytes := bytes.Repeat([]byte("SAMPLE-EXTRA-CLIP-"), 1200)

	if err := os.WriteFile(filepath.Join(torrentDir, "README.txt"), readmeBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(torrentDir, "Juno.2007.1080p.YTS.mp4"), videoBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(torrentDir, "Sample.mp4"), sampleBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Build real .torrent metainfo from qBit directory
	info := metainfo.Info{PieceLength: 16384}
	if err := info.BuildFromFilePath(torrentDir); err != nil {
		t.Fatal(err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{InfoBytes: infoBytes}
	var metaBuf bytes.Buffer
	if err := mi.Write(&metaBuf); err != nil {
		t.Fatal(err)
	}
	rawMeta := metaBuf.Bytes()

	// Place a copy of ONLY the video under a completely different Jellyfin library name!
	libVideo := filepath.Join(tmp, "Media", "Movies", "Juno (2007) [tmdbid-7326]", "Juno (2007).mp4")
	if err := os.MkdirAll(filepath.Dir(libVideo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(libVideo, videoBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Plan adoption via exact byte-size match against indexed library media_files
	bySize := map[int64][]domain.MediaFile{
		int64(len(videoBytes)): {{
			ID:           "mf-juno",
			MediaItemID:  "med-juno",
			AbsolutePath: libVideo,
			SizeBytes:    int64(len(videoBytes)),
		}},
	}
	plan, parsedInfo, err := bittorrent.BuildForeignAdoptionPlan(rawMeta, bittorrent.AdoptPlanOptions{
		SourceDirs:       []string{qbitRoot},
		MediaFilesBySize: bySize,
		Category:         "radarr",
	})
	if err != nil {
		t.Fatalf("build adoption plan: %v", err)
	}
	if !plan.Adoptable {
		t.Fatalf("expected plan adoptable, got unmatched=%v", plan.UnmatchedReasons)
	}
	if plan.ReclaimableBytes != int64(len(videoBytes)) {
		t.Fatalf("reclaimable bytes mismatch: got %d want %d", plan.ReclaimableBytes, len(videoBytes))
	}
	if plan.PartfileBytes != int64(len(readmeBytes)+len(sampleBytes)) {
		t.Fatalf("partfile bytes mismatch: got %d want %d", plan.PartfileBytes, len(readmeBytes)+len(sampleBytes))
	}

	// 2. Compact non-media files into .partfile & verify 100% SHA-1 piece integrity
	partfile := filepath.Join(tmp, "partfiles", plan.InfoHash+".parts")
	maps, hasPF, err := bittorrent.CompactForeignPartfile(plan, "dl-adopt-1", partfile)
	if err != nil || !hasPF {
		t.Fatalf("compact partfile failed: hasPF=%v err=%v", hasPF, err)
	}
	verified, total, err := bittorrent.VerifyMappedPieces(parsedInfo, maps, partfile)
	if err != nil || verified != total {
		t.Fatalf("expected 100%% SHA-1 verification, got %d/%d err=%v", verified, total, err)
	}

	// 3. Delete qBit's entire duplicate copy now to PROVE yarrr seeds strictly from Media + .partfile!
	if err := os.RemoveAll(qbitRoot); err != nil {
		t.Fatal(err)
	}
	verifiedAfter, _, err := bittorrent.VerifyMappedPieces(parsedInfo, maps, partfile)
	if err != nil || verifiedAfter != total {
		t.Fatalf("post-qbit-delete verification failed: %d/%d err=%v", verifiedAfter, total, err)
	}

	// 4. Register into SwarmClient over loopback AirVPN & confirm 100% complete seeding
	mgr := airvpn.NewManager(true, airvpn.WireGuardConfig{}, 0, nil, func(_ context.Context, _ airvpn.WireGuardConfig, _ int) (airvpn.TunnelBackend, error) {
		return airvpn.NewLoopbackBackend(), nil
	})
	if err := mgr.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer mgr.DropTunnel()

	sc, err := bittorrent.NewSwarmClient(context.Background(), mgr, bittorrent.SwarmOptions{
		StagingDir: filepath.Join(tmp, "staging"),
		DisableDHT: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()

	tor, err := sc.AddPreMappedSeedingTorrent(rawMeta, partfile, maps)
	if err != nil {
		t.Fatalf("AddPreMappedSeedingTorrent failed: %v", err)
	}
	if tor.BytesCompleted() != tor.Length() {
		t.Fatalf("expected 100%% seeding immediately, got %d/%d", tor.BytesCompleted(), tor.Length())
	}

	// 5. Negative test: flipping 1 byte in library file MUST fail SHA-1 piece verification!
	corrupted := append([]byte(nil), videoBytes...)
	corrupted[len(corrupted)/2] ^= 0xff
	if err := os.WriteFile(libVideo, corrupted, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := bittorrent.VerifyMappedPieces(parsedInfo, maps, partfile); err == nil {
		t.Fatalf("expected SHA-1 verification failure after 1-byte tamper, got nil")
	}

	// 6. qBittorrent .fastresume parser test
	frPath := filepath.Join(tmp, "test.fastresume")
	frBytes, _ := bencode.Marshal(map[string]any{
		"qBt-category": "radarr",
		"qBt-savePath": "/data",
		"qBt-name":     "Juno.2007.1080p.BluRay.YTS",
	})
	_ = os.WriteFile(frPath, frBytes, 0o644)
	fr, err := bittorrent.ParseQBitFastResume(frPath)
	if err != nil || fr.Category != "radarr" || fr.SavePath != "/data" {
		t.Fatalf("unexpected fastresume parse: %+v err=%v", fr, err)
	}
}
