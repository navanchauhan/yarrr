package store_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/store"
)

func TestStoreWALAndSeededDefaults(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "yarrr.sqlite")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	if !st.IsWAL() {
		t.Fatalf("expected SQLite WAL mode to be enabled")
	}

	ctx := context.Background()
	prof, err := st.GetMediaProfile(ctx, "prof-hd-2gb-hr")
	if err != nil {
		t.Fatalf("get default profile: %v", err)
	}
	if prof.Name != "HD 2GB/hr" || prof.AutoUpgrade || prof.SizeCaps.Movie != 33.3 || prof.SizeCaps.Series != 25.0 {
		t.Fatalf("unexpected default profile: %+v", prof)
	}
	if !prof.SourcePriority.PreferUsenetOverBitTorrent {
		t.Fatalf("expected prefer_usenet_over_bittorrent=true")
	}

	indexers, err := st.ListIndexers(ctx)
	if err != nil {
		t.Fatalf("list indexers: %v", err)
	}
	byID := map[string]domain.Indexer{}
	for _, idx := range indexers {
		byID[idx.ID] = idx
	}
	for _, id := range []string{"idx-nzbgeek", "idx-tpb", "idx-yts"} {
		if !byID[id].Enabled {
			t.Fatalf("expected %s enabled by default", id)
		}
	}
	if byID["idx-limetorrents"].Enabled {
		t.Fatalf("expected idx-limetorrents disabled by default")
	}
}

func TestStoreEventsAndIdempotency(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "events.sqlite"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	ch, unsub := st.SubscribeEvents()
	defer unsub()

	ev, err := st.EmitEvent(ctx, "media.added", "media_item", "med-1", map[string]any{"title": "Dune"})
	if err != nil {
		t.Fatalf("emit event: %v", err)
	}
	got := <-ch
	if got.EventID != ev.EventID || got.Seq != 1 {
		t.Fatalf("unexpected subscriber event: %+v", got)
	}

	if err := st.SaveIdempotency(ctx, "key-1", store.CachedResponse{
		Method: "POST", Path: "/api/v1/media", RequestSHA256: "abc", StatusCode: 201, Body: []byte(`{"ok":true}`),
	}); err != nil {
		t.Fatalf("save idempotency: %v", err)
	}
	cached, ok, err := st.GetIdempotency(ctx, "key-1")
	if err != nil || !ok || cached.StatusCode != 201 {
		t.Fatalf("unexpected cached response: ok=%v err=%v cached=%+v", ok, err, cached)
	}
}
