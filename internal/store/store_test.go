package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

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

func TestStoreOnlineMigrationPre030(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.sqlite")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a 0.2.1 database without release-date columns and with the old blocklist CHECK constraint.
	_, err = raw.Exec(`
		PRAGMA journal_mode = WAL;
		CREATE TABLE root_folders (id TEXT PRIMARY KEY, media_type TEXT NOT NULL, path TEXT NOT NULL UNIQUE, recycle_path TEXT NOT NULL, recycle_retention_days INTEGER NOT NULL DEFAULT 30, adopted_in_place INTEGER NOT NULL DEFAULT 1, created_at TEXT NOT NULL DEFAULT '');
		CREATE TABLE media_profiles (id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, is_default INTEGER NOT NULL DEFAULT 0, auto_upgrade INTEGER NOT NULL DEFAULT 0, primary_resolution TEXT NOT NULL DEFAULT '1080p', cutoff_quality TEXT NOT NULL DEFAULT 'Bluray-1080p', fallback_resolutions_json TEXT NOT NULL DEFAULT '["2160p"]', allow_auto_upgrade_to_fallback INTEGER NOT NULL DEFAULT 0, movie_max_mb_per_min REAL NOT NULL DEFAULT 33.3, tv_max_mb_per_min REAL NOT NULL DEFAULT 25.0, prefer_usenet_over_bittorrent INTEGER NOT NULL DEFAULT 1, min_seeders INTEGER NOT NULL DEFAULT 1, metadata_stuck_timeout_sec INTEGER NOT NULL DEFAULT 3600, no_progress_stall_timeout_sec INTEGER NOT NULL DEFAULT 86400, reject_poison_files INTEGER NOT NULL DEFAULT 1, subtitle_languages_json TEXT NOT NULL DEFAULT '["en"]', extensions_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '');
		CREATE TABLE collections (id TEXT PRIMARY KEY, tmdb_id INTEGER NOT NULL UNIQUE, title TEXT NOT NULL, overview TEXT NOT NULL DEFAULT '', poster_url TEXT NOT NULL DEFAULT '', monitored INTEGER NOT NULL DEFAULT 0, root_folder_id TEXT, profile_id TEXT, created_at TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '');
		CREATE TABLE media_items (id TEXT PRIMARY KEY, media_type TEXT NOT NULL, title TEXT NOT NULL, sort_title TEXT NOT NULL, year INTEGER, runtime_minutes INTEGER, tmdb_id INTEGER, tvdb_id INTEGER, imdb_id TEXT, collection_id TEXT, root_folder_id TEXT NOT NULL, folder_path TEXT NOT NULL, profile_id TEXT NOT NULL, monitored INTEGER NOT NULL DEFAULT 1, adopted_in_place INTEGER NOT NULL DEFAULT 0, write_nfo INTEGER NOT NULL DEFAULT 1, metadata_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '');
		CREATE TABLE episodes (id TEXT PRIMARY KEY, series_id TEXT NOT NULL, tvdb_episode_id INTEGER UNIQUE, season_number INTEGER NOT NULL, episode_number INTEGER NOT NULL, title TEXT NOT NULL DEFAULT '', air_date TEXT, runtime_minutes INTEGER, monitored INTEGER NOT NULL DEFAULT 1, metadata_json TEXT NOT NULL DEFAULT '{}');
		CREATE TABLE blocklist (id TEXT PRIMARY KEY, media_item_id TEXT, episode_id TEXT, protocol TEXT NOT NULL, release_id TEXT NOT NULL, info_hash TEXT, release_title TEXT NOT NULL, reason TEXT NOT NULL CHECK (reason IN ('zero_seeders','metadata_stuck','no_progress_stall','poison_file','password_protected','fake_extension','par2_unrepairable','manual')), created_at TEXT NOT NULL DEFAULT '', UNIQUE(protocol, release_id));
		INSERT INTO root_folders(id, media_type, path, recycle_path) VALUES ('rf-m', 'movie', '/movies', '/movies/.recycle');
		INSERT INTO media_profiles(id, name, is_default) VALUES ('prof-hd-2gb-hr', 'HD 2GB/hr', 1);
		INSERT INTO media_items(id, media_type, title, sort_title, year, root_folder_id, folder_path, profile_id) VALUES ('med-1', 'movie', 'Juno', 'juno', 2007, 'rf-m', '/movies/Juno (2007)', 'prof-hd-2gb-hr');
		INSERT INTO blocklist(id, media_item_id, protocol, release_id, release_title, reason) VALUES ('bl-old', 'med-1', 'usenet', 'old-rel', 'Old.Rel', 'password_protected');
	`)
	_ = raw.Close()
	if err != nil {
		t.Fatalf("seed legacy db: %v", err)
	}

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open migrated db: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	item, err := st.GetMediaItem(ctx, "med-1")
	if err != nil || item.Title != "Juno" || item.MinimumAvailability != domain.AvailabilityReleased {
		t.Fatalf("migrated media item unexpected: %+v err=%v", item, err)
	}
	// Verify new blocklist reasons work AND old row was preserved.
	if err := st.AddBlocklist(ctx, domain.BlocklistEntry{
		MediaItemID: "med-1", Protocol: domain.ProtocolUsenet, ReleaseID: "dead-430", ReleaseTitle: "Dead.430", Reason: "nntp_missing_article",
	}); err != nil {
		t.Fatalf("expected migrated blocklist to accept nntp_missing_article, got: %v", err)
	}
	okOld, _ := st.IsBlocklisted(ctx, domain.ProtocolUsenet, "old-rel")
	okNew, _ := st.IsBlocklisted(ctx, domain.ProtocolUsenet, "dead-430")
	if !okOld || !okNew {
		t.Fatalf("expected both old and new blocklist entries preserved: old=%v new=%v", okOld, okNew)
	}
}
