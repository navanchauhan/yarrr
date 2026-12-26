package worker

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/store"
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
