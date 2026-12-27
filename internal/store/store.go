package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"github.com/navanchauhan/yarrr/internal/domain"
)

const schemaDDL = `
PRAGMA foreign_keys = ON;

CREATE TABLE IF NOT EXISTS schema_migrations (
    version INTEGER PRIMARY KEY,
    name TEXT NOT NULL,
    applied_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE IF NOT EXISTS root_folders (
    id TEXT PRIMARY KEY,
    media_type TEXT NOT NULL CHECK (media_type IN ('movie', 'series', 'book', 'music')),
    path TEXT NOT NULL UNIQUE,
    recycle_path TEXT NOT NULL,
    recycle_retention_days INTEGER NOT NULL DEFAULT 30 CHECK (recycle_retention_days >= 1),
    adopted_in_place INTEGER NOT NULL DEFAULT 1 CHECK (adopted_in_place IN (0, 1)),
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE IF NOT EXISTS media_profiles (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    is_default INTEGER NOT NULL DEFAULT 0 CHECK (is_default IN (0, 1)),
    auto_upgrade INTEGER NOT NULL DEFAULT 0 CHECK (auto_upgrade IN (0, 1)),
    primary_resolution TEXT NOT NULL DEFAULT '1080p',
    cutoff_quality TEXT NOT NULL DEFAULT 'Bluray-1080p',
    fallback_resolutions_json TEXT NOT NULL DEFAULT '["2160p"]',
    allow_auto_upgrade_to_fallback INTEGER NOT NULL DEFAULT 0 CHECK (allow_auto_upgrade_to_fallback IN (0, 1)),
    movie_max_mb_per_min REAL NOT NULL DEFAULT 33.3 CHECK (movie_max_mb_per_min > 0),
    tv_max_mb_per_min REAL NOT NULL DEFAULT 25.0 CHECK (tv_max_mb_per_min > 0),
    prefer_usenet_over_bittorrent INTEGER NOT NULL DEFAULT 1 CHECK (prefer_usenet_over_bittorrent IN (0, 1)),
    min_seeders INTEGER NOT NULL DEFAULT 1 CHECK (min_seeders >= 1),
    metadata_stuck_timeout_sec INTEGER NOT NULL DEFAULT 3600 CHECK (metadata_stuck_timeout_sec >= 60),
    no_progress_stall_timeout_sec INTEGER NOT NULL DEFAULT 86400 CHECK (no_progress_stall_timeout_sec >= 300),
    reject_poison_files INTEGER NOT NULL DEFAULT 1 CHECK (reject_poison_files IN (0, 1)),
    subtitle_languages_json TEXT NOT NULL DEFAULT '["en"]',
    extensions_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE IF NOT EXISTS collections (
    id TEXT PRIMARY KEY,
    tmdb_id INTEGER NOT NULL UNIQUE,
    title TEXT NOT NULL,
    overview TEXT NOT NULL DEFAULT '',
    poster_url TEXT NOT NULL DEFAULT '',
    monitored INTEGER NOT NULL DEFAULT 0 CHECK (monitored IN (0, 1)),
    root_folder_id TEXT REFERENCES root_folders(id) ON DELETE RESTRICT,
    profile_id TEXT REFERENCES media_profiles(id) ON DELETE RESTRICT,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE IF NOT EXISTS media_items (
    id TEXT PRIMARY KEY,
    media_type TEXT NOT NULL CHECK (media_type IN ('movie', 'series', 'book', 'music')),
    title TEXT NOT NULL,
    sort_title TEXT NOT NULL,
    year INTEGER CHECK (year IS NULL OR (year >= 1888 AND year <= 2200)),
    runtime_minutes INTEGER CHECK (runtime_minutes IS NULL OR runtime_minutes > 0),
    tmdb_id INTEGER,
    tvdb_id INTEGER,
    imdb_id TEXT,
    collection_id TEXT REFERENCES collections(id) ON DELETE SET NULL,
    root_folder_id TEXT NOT NULL REFERENCES root_folders(id) ON DELETE RESTRICT,
    folder_path TEXT NOT NULL,
    profile_id TEXT NOT NULL REFERENCES media_profiles(id) ON DELETE RESTRICT,
    monitored INTEGER NOT NULL DEFAULT 1 CHECK (monitored IN (0, 1)),
    minimum_availability TEXT NOT NULL DEFAULT 'released' CHECK (minimum_availability IN ('announced', 'in_cinemas', 'released')),
    in_cinemas_date TEXT,
    digital_release_date TEXT,
    physical_release_date TEXT,
    last_searched_at TEXT,
    adopted_in_place INTEGER NOT NULL DEFAULT 0 CHECK (adopted_in_place IN (0, 1)),
    write_nfo INTEGER NOT NULL DEFAULT 1 CHECK (write_nfo IN (0, 1)),
    metadata_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    UNIQUE (media_type, tmdb_id),
    UNIQUE (media_type, tvdb_id)
);

CREATE TABLE IF NOT EXISTS episodes (
    id TEXT PRIMARY KEY,
    series_id TEXT NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
    tvdb_episode_id INTEGER UNIQUE,
    season_number INTEGER NOT NULL CHECK (season_number >= 0),
    episode_number INTEGER NOT NULL CHECK (episode_number >= 0),
    title TEXT NOT NULL DEFAULT '',
    air_date TEXT,
    runtime_minutes INTEGER CHECK (runtime_minutes IS NULL OR runtime_minutes > 0),
    monitored INTEGER NOT NULL DEFAULT 1 CHECK (monitored IN (0, 1)),
    metadata_json TEXT NOT NULL DEFAULT '{}',
    UNIQUE (series_id, season_number, episode_number)
);

CREATE TABLE IF NOT EXISTS media_files (
    id TEXT PRIMARY KEY,
    media_item_id TEXT NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
    episode_id TEXT REFERENCES episodes(id) ON DELETE CASCADE,
    relative_path TEXT NOT NULL,
    absolute_path TEXT NOT NULL UNIQUE,
    size_bytes INTEGER NOT NULL CHECK (size_bytes > 0),
    sha256 TEXT,
    quality TEXT NOT NULL DEFAULT 'unknown',
    resolution TEXT NOT NULL DEFAULT 'unknown',
    source_protocol TEXT CHECK (source_protocol IN ('usenet', 'bittorrent', 'adopted')),
    adopted_in_place INTEGER NOT NULL DEFAULT 0 CHECK (adopted_in_place IN (0, 1)),
    nfo_path TEXT,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE IF NOT EXISTS subtitles (
    id TEXT PRIMARY KEY,
    media_file_id TEXT NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
    provider TEXT NOT NULL CHECK (provider IN ('opensubtitles', 'local')),
    language TEXT NOT NULL,
    forced INTEGER NOT NULL DEFAULT 0 CHECK (forced IN (0, 1)),
    hearing_impaired INTEGER NOT NULL DEFAULT 0 CHECK (hearing_impaired IN (0, 1)),
    file_path TEXT NOT NULL UNIQUE,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE IF NOT EXISTS indexers (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    kind TEXT NOT NULL CHECK (kind IN ('newznab', 'torznab', 'rss', 'native_tpb', 'native_yts', 'native_limetorrents')),
    protocol TEXT NOT NULL CHECK (protocol IN ('usenet', 'bittorrent')),
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    base_url TEXT NOT NULL,
    priority INTEGER NOT NULL DEFAULT 50 CHECK (priority >= 1 AND priority <= 100),
    timeout_ms INTEGER NOT NULL DEFAULT 15000 CHECK (timeout_ms >= 1000),
    config_json TEXT NOT NULL DEFAULT '{}',
    secret_ref TEXT,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE IF NOT EXISTS downloads (
    id TEXT PRIMARY KEY,
    media_item_id TEXT REFERENCES media_items(id) ON DELETE SET NULL,
    episode_id TEXT REFERENCES episodes(id) ON DELETE SET NULL,
    indexer_id TEXT REFERENCES indexers(id) ON DELETE SET NULL,
    protocol TEXT NOT NULL CHECK (protocol IN ('usenet', 'bittorrent')),
    release_id TEXT NOT NULL,
    release_title TEXT NOT NULL,
    download_url TEXT,
    info_hash TEXT,
    status TEXT NOT NULL CHECK (status IN (
        'queued', 'fetching_metadata', 'downloading', 'verifying', 'unpacking',
        'importing', 'seeding', 'completed', 'paused_vpn_down', 'blocklisted', 'failed'
    )),
    progress_pct REAL NOT NULL DEFAULT 0.0 CHECK (progress_pct >= 0.0 AND progress_pct <= 100.0),
    bytes_total INTEGER NOT NULL DEFAULT 0 CHECK (bytes_total >= 0),
    bytes_done INTEGER NOT NULL DEFAULT 0 CHECK (bytes_done >= 0),
    bytes_uploaded INTEGER NOT NULL DEFAULT 0 CHECK (bytes_uploaded >= 0),
    seed_ratio REAL NOT NULL DEFAULT 0.0 CHECK (seed_ratio >= 0.0),
    staging_path TEXT,
    partfile_path TEXT,
    metainfo_path TEXT,
    last_progress_at TEXT,
    metadata_started_at TEXT,
    heartbeat_at TEXT,
    worker_lease_id TEXT,
    recovery_attempts INTEGER NOT NULL DEFAULT 0 CHECK (recovery_attempts >= 0),
    next_retry_at TEXT,
    error_code TEXT,
    error_message TEXT,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE IF NOT EXISTS torrent_file_maps (
    id TEXT PRIMARY KEY,
    download_id TEXT NOT NULL REFERENCES downloads(id) ON DELETE CASCADE,
    torrent_file_index INTEGER NOT NULL CHECK (torrent_file_index >= 0),
    torrent_rel_path TEXT NOT NULL,
    torrent_byte_offset INTEGER NOT NULL CHECK (torrent_byte_offset >= 0),
    torrent_byte_length INTEGER NOT NULL CHECK (torrent_byte_length >= 0),
    storage_kind TEXT NOT NULL CHECK (storage_kind IN ('staging', 'library_relocated', 'boundary_partfile', 'skipped')),
    disk_path TEXT,
    partfile_offset INTEGER NOT NULL DEFAULT 0 CHECK (partfile_offset >= 0),
    media_file_id TEXT REFERENCES media_files(id) ON DELETE SET NULL,
    UNIQUE (download_id, torrent_file_index)
);

CREATE TABLE IF NOT EXISTS blocklist (
    id TEXT PRIMARY KEY,
    media_item_id TEXT REFERENCES media_items(id) ON DELETE CASCADE,
    episode_id TEXT REFERENCES episodes(id) ON DELETE CASCADE,
    protocol TEXT NOT NULL CHECK (protocol IN ('usenet', 'bittorrent')),
    release_id TEXT NOT NULL,
    info_hash TEXT,
    release_title TEXT NOT NULL,
    reason TEXT NOT NULL CHECK (reason IN (
        'zero_seeders', 'metadata_stuck', 'no_progress_stall',
        'poison_file', 'password_protected', 'fake_extension',
        'par2_unrepairable', 'nntp_missing_article', 'unpack_failed', 'manual'
    )),
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    UNIQUE (protocol, release_id)
);

CREATE TABLE IF NOT EXISTS recycle_entries (
    id TEXT PRIMARY KEY,
    root_folder_id TEXT NOT NULL REFERENCES root_folders(id) ON DELETE CASCADE,
    media_item_id TEXT REFERENCES media_items(id) ON DELETE SET NULL,
    episode_id TEXT REFERENCES episodes(id) ON DELETE SET NULL,
    original_path TEXT NOT NULL,
    recycled_path TEXT NOT NULL UNIQUE,
    companion_paths_json TEXT NOT NULL DEFAULT '[]',
    reason TEXT NOT NULL CHECK (reason IN ('upgrade', 'manual_delete')),
    recycled_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    expires_at TEXT NOT NULL,
    pruned_at TEXT
);

CREATE TABLE IF NOT EXISTS sync_targets (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('jellyfin', 'trakt')),
    name TEXT NOT NULL UNIQUE,
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    base_url TEXT NOT NULL DEFAULT '',
    config_json TEXT NOT NULL DEFAULT '{}',
    last_sync_at TEXT,
    last_sync_status TEXT,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE IF NOT EXISTS idempotency_keys (
    key TEXT PRIMARY KEY,
    method TEXT NOT NULL,
    path TEXT NOT NULL,
    request_sha256 TEXT NOT NULL,
    status_code INTEGER NOT NULL,
    response_body BLOB NOT NULL,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE IF NOT EXISTS events (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id TEXT NOT NULL UNIQUE,
    event_type TEXT NOT NULL,
    entity_type TEXT NOT NULL,
    entity_id TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE INDEX IF NOT EXISTS idx_media_items_type_monitored ON media_items(media_type, monitored);
CREATE INDEX IF NOT EXISTS idx_episodes_series_season ON episodes(series_id, season_number, episode_number);
CREATE INDEX IF NOT EXISTS idx_downloads_status_protocol ON downloads(status, protocol);
CREATE INDEX IF NOT EXISTS idx_blocklist_item ON blocklist(media_item_id, episode_id);
CREATE INDEX IF NOT EXISTS idx_recycle_expires ON recycle_entries(expires_at) WHERE pruned_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_events_type_seq ON events(event_type, seq);
`

var ErrNotFound = errors.New("not found")

type Store struct {
	db      *sql.DB
	walMode bool

	subMu       sync.RWMutex
	subscribers map[chan domain.DomainEvent]struct{}
}

func Open(dbPath string) (*Store, error) {
	dsn := dbPath
	if !strings.Contains(dsn, "?") {
		dsn += "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	// SQLite WAL with modernc.org/sqlite serializes writers cleanly with a single pooled connection,
	// eliminating intra-process SQLITE_BUSY write races while busy_timeout(5000) protects external readers.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	var mode string
	if err := db.QueryRow("PRAGMA journal_mode;").Scan(&mode); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("check journal_mode: %w", err)
	}
	if _, err := db.Exec("PRAGMA foreign_keys = ON;"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("enable foreign_keys: %w", err)
	}
	if _, err := db.Exec(schemaDDL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply schema DDL: %w", err)
	}
	// Non-destructive online migrations for existing SQLite databases.
	_, _ = db.Exec(`ALTER TABLE downloads ADD COLUMN download_url TEXT;`)
	_, _ = db.Exec(`ALTER TABLE downloads ADD COLUMN metainfo_path TEXT;`)
	_, _ = db.Exec(`ALTER TABLE torrent_file_maps ADD COLUMN partfile_offset INTEGER NOT NULL DEFAULT 0;`)
	_, _ = db.Exec(`ALTER TABLE media_items ADD COLUMN minimum_availability TEXT NOT NULL DEFAULT 'released';`)
	_, _ = db.Exec(`ALTER TABLE media_items ADD COLUMN in_cinemas_date TEXT;`)
	_, _ = db.Exec(`ALTER TABLE media_items ADD COLUMN digital_release_date TEXT;`)
	_, _ = db.Exec(`ALTER TABLE media_items ADD COLUMN physical_release_date TEXT;`)
	_, _ = db.Exec(`ALTER TABLE media_items ADD COLUMN last_searched_at TEXT;`)
	_, _ = db.Exec(`ALTER TABLE downloads ADD COLUMN heartbeat_at TEXT;`)
	_, _ = db.Exec(`ALTER TABLE downloads ADD COLUMN worker_lease_id TEXT;`)
	_, _ = db.Exec(`ALTER TABLE downloads ADD COLUMN recovery_attempts INTEGER NOT NULL DEFAULT 0;`)
	_, _ = db.Exec(`ALTER TABLE downloads ADD COLUMN next_retry_at TEXT;`)
	if err := migrateBlocklistReasons(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate blocklist reasons: %w", err)
	}

	s := &Store{
		db:          db,
		walMode:     strings.EqualFold(mode, "wal"),
		subscribers: make(map[chan domain.DomainEvent]struct{}),
	}
	if err := s.seedDefaults(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("seed defaults: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) DB() *sql.DB {
	return s.db
}

func (s *Store) IsWAL() bool {
	return s.walMode
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Store) seedDefaults(ctx context.Context) error {
	prof := domain.DefaultHD2GBHrProfile()
	if err := s.UpsertMediaProfile(ctx, prof, true); err != nil {
		return err
	}
	// Seed built-in indexers: NZBgeek, TPB, YTS enabled; LimeTorrents strictly disabled by default (RULING-03).
	defaultIndexers := []domain.Indexer{
		{ID: "idx-nzbgeek", Name: "NZBgeek", Kind: "newznab", Protocol: domain.ProtocolUsenet, Enabled: true, BaseURL: "https://api.nzbgeek.info/api", Priority: 10, TimeoutMS: 15000, ConfigJSON: "{}", SecretRef: "YARRR_NZBGEEK_API_KEY"},
		{ID: "idx-tpb", Name: "The Pirate Bay", Kind: "native_tpb", Protocol: domain.ProtocolBitTorrent, Enabled: true, BaseURL: "https://apibay.org", Priority: 40, TimeoutMS: 15000, ConfigJSON: "{}"},
		{ID: "idx-yts", Name: "YTS", Kind: "native_yts", Protocol: domain.ProtocolBitTorrent, Enabled: true, BaseURL: "https://yts.rs/api/v2", Priority: 45, TimeoutMS: 15000, ConfigJSON: "{}"},
		{ID: "idx-limetorrents", Name: "LimeTorrents", Kind: "native_limetorrents", Protocol: domain.ProtocolBitTorrent, Enabled: false, BaseURL: "https://www.limetorrents.lol", Priority: 90, TimeoutMS: 15000, ConfigJSON: `{"shipped_disabled_by_default":true}`},
	}
	for _, idx := range defaultIndexers {
		if _, err := s.db.ExecContext(ctx, `
			INSERT OR IGNORE INTO indexers(id, name, kind, protocol, enabled, base_url, priority, timeout_ms, config_json, secret_ref)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			idx.ID, idx.Name, idx.Kind, string(idx.Protocol), boolToInt(idx.Enabled),
			idx.BaseURL, idx.Priority, idx.TimeoutMS, idx.ConfigJSON, idx.SecretRef,
		); err != nil {
			return err
		}
	}
	return nil
}

// --- Root Folders ---

func (s *Store) CreateRootFolder(ctx context.Context, rf domain.RootFolder) (domain.RootFolder, error) {
	if rf.ID == "" {
		rf.ID = "rf-" + uuid.NewString()[:8]
	}
	if rf.RecycleRetentionDays <= 0 {
		rf.RecycleRetentionDays = 30
	}
	if rf.RecyclePath == "" {
		rf.RecyclePath = strings.TrimRight(rf.Path, "/") + "/.recycle"
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO root_folders(id, media_type, path, recycle_path, recycle_retention_days, adopted_in_place)
		VALUES (?, ?, ?, ?, ?, ?)`,
		rf.ID, string(rf.MediaType), rf.Path, rf.RecyclePath, rf.RecycleRetentionDays, boolToInt(rf.AdoptedInPlace),
	)
	return rf, err
}

func (s *Store) GetRootFolder(ctx context.Context, id string) (domain.RootFolder, error) {
	var rf domain.RootFolder
	var mt string
	var adopted int
	var createdAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, media_type, path, recycle_path, recycle_retention_days, adopted_in_place, created_at
		FROM root_folders WHERE id = ?`, id,
	).Scan(&rf.ID, &mt, &rf.Path, &rf.RecyclePath, &rf.RecycleRetentionDays, &adopted, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return rf, ErrNotFound
	}
	if err != nil {
		return rf, err
	}
	rf.MediaType = domain.MediaType(mt)
	rf.AdoptedInPlace = adopted == 1
	rf.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	return rf, nil
}

func (s *Store) ListRootFolders(ctx context.Context) ([]domain.RootFolder, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, media_type, path, recycle_path, recycle_retention_days, adopted_in_place, created_at FROM root_folders ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.RootFolder
	for rows.Next() {
		var rf domain.RootFolder
		var mt, createdAt string
		var adopted int
		if err := rows.Scan(&rf.ID, &mt, &rf.Path, &rf.RecyclePath, &rf.RecycleRetentionDays, &adopted, &createdAt); err != nil {
			return nil, err
		}
		rf.MediaType = domain.MediaType(mt)
		rf.AdoptedInPlace = adopted == 1
		rf.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
		out = append(out, rf)
	}
	return out, rows.Err()
}

// --- Media Profiles ---

func (s *Store) UpsertMediaProfile(ctx context.Context, p domain.MediaProfile, ignoreIfExists bool) error {
	if p.ID == "" {
		p.ID = "prof-" + uuid.NewString()[:8]
	}
	fbJSON, _ := json.Marshal(p.FallbackResolutions)
	subJSON, _ := json.Marshal(p.SubtitleLanguages)
	extJSON, _ := json.Marshal(p.Extensions)
	verb := "INSERT INTO media_profiles"
	tail := `ON CONFLICT(id) DO UPDATE SET
		name=excluded.name, is_default=excluded.is_default, auto_upgrade=excluded.auto_upgrade,
		primary_resolution=excluded.primary_resolution, cutoff_quality=excluded.cutoff_quality,
		fallback_resolutions_json=excluded.fallback_resolutions_json,
		allow_auto_upgrade_to_fallback=excluded.allow_auto_upgrade_to_fallback,
		movie_max_mb_per_min=excluded.movie_max_mb_per_min, tv_max_mb_per_min=excluded.tv_max_mb_per_min,
		prefer_usenet_over_bittorrent=excluded.prefer_usenet_over_bittorrent,
		min_seeders=excluded.min_seeders, metadata_stuck_timeout_sec=excluded.metadata_stuck_timeout_sec,
		no_progress_stall_timeout_sec=excluded.no_progress_stall_timeout_sec,
		reject_poison_files=excluded.reject_poison_files,
		subtitle_languages_json=excluded.subtitle_languages_json, extensions_json=excluded.extensions_json,
		updated_at=strftime('%Y-%m-%dT%H:%M:%fZ', 'now')`
	if ignoreIfExists {
		verb = "INSERT OR IGNORE INTO media_profiles"
		tail = ""
	}
	query := fmt.Sprintf(`%s(
		id, name, is_default, auto_upgrade, primary_resolution, cutoff_quality,
		fallback_resolutions_json, allow_auto_upgrade_to_fallback,
		movie_max_mb_per_min, tv_max_mb_per_min, prefer_usenet_over_bittorrent,
		min_seeders, metadata_stuck_timeout_sec, no_progress_stall_timeout_sec,
		reject_poison_files, subtitle_languages_json, extensions_json
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) %s`, verb, tail)
	_, err := s.db.ExecContext(ctx, query,
		p.ID, p.Name, boolToInt(p.IsDefault), boolToInt(p.AutoUpgrade), p.PrimaryResolution, p.CutoffQuality,
		string(fbJSON), boolToInt(p.AllowAutoUpgradeToFallbck),
		p.SizeCaps.Movie, p.SizeCaps.Series, boolToInt(p.SourcePriority.PreferUsenetOverBitTorrent),
		p.TorrentHygiene.MinSeeders, p.TorrentHygiene.MetadataStuckTimeoutSeconds, p.TorrentHygiene.NoProgressStallTimeoutSecond,
		boolToInt(p.TorrentHygiene.RejectPoisonFiles), string(subJSON), string(extJSON),
	)
	return err
}

func scanProfile(scan func(dest ...any) error) (domain.MediaProfile, error) {
	p := domain.DefaultHD2GBHrProfile()
	var isDef, autoUp, allowFB, prefUsenet, rejectPoison int
	var fbJSON, subJSON, extJSON string
	err := scan(
		&p.ID, &p.Name, &isDef, &autoUp, &p.PrimaryResolution, &p.CutoffQuality,
		&fbJSON, &allowFB, &p.SizeCaps.Movie, &p.SizeCaps.Series, &prefUsenet,
		&p.TorrentHygiene.MinSeeders, &p.TorrentHygiene.MetadataStuckTimeoutSeconds,
		&p.TorrentHygiene.NoProgressStallTimeoutSecond, &rejectPoison, &subJSON, &extJSON,
	)
	if err != nil {
		return p, err
	}
	p.IsDefault = isDef == 1
	p.AutoUpgrade = autoUp == 1
	p.AllowAutoUpgradeToFallbck = allowFB == 1
	p.SourcePriority.PreferUsenetOverBitTorrent = prefUsenet == 1
	p.TorrentHygiene.RejectPoisonFiles = rejectPoison == 1
	_ = json.Unmarshal([]byte(fbJSON), &p.FallbackResolutions)
	_ = json.Unmarshal([]byte(subJSON), &p.SubtitleLanguages)
	_ = json.Unmarshal([]byte(extJSON), &p.Extensions)
	return p, nil
}

func (s *Store) GetMediaProfile(ctx context.Context, id string) (domain.MediaProfile, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, is_default, auto_upgrade, primary_resolution, cutoff_quality,
		       fallback_resolutions_json, allow_auto_upgrade_to_fallback,
		       movie_max_mb_per_min, tv_max_mb_per_min, prefer_usenet_over_bittorrent,
		       min_seeders, metadata_stuck_timeout_sec, no_progress_stall_timeout_sec,
		       reject_poison_files, subtitle_languages_json, extensions_json
		FROM media_profiles WHERE id = ?`, id)
	p, err := scanProfile(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

func (s *Store) ListMediaProfiles(ctx context.Context) ([]domain.MediaProfile, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, is_default, auto_upgrade, primary_resolution, cutoff_quality,
		       fallback_resolutions_json, allow_auto_upgrade_to_fallback,
		       movie_max_mb_per_min, tv_max_mb_per_min, prefer_usenet_over_bittorrent,
		       min_seeders, metadata_stuck_timeout_sec, no_progress_stall_timeout_sec,
		       reject_poison_files, subtitle_languages_json, extensions_json
		FROM media_profiles ORDER BY is_default DESC, name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.MediaProfile
	for rows.Next() {
		p, err := scanProfile(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// --- Collections & Media Items ---

func (s *Store) UpsertCollection(ctx context.Context, c domain.Collection) (domain.Collection, error) {
	if c.ID == "" {
		c.ID = "col-" + uuid.NewString()[:8]
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO collections(id, tmdb_id, title, overview, poster_url, monitored, root_folder_id, profile_id)
		VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''))
		ON CONFLICT(tmdb_id) DO UPDATE SET
			title=excluded.title, overview=excluded.overview, poster_url=excluded.poster_url,
			monitored=excluded.monitored, updated_at=strftime('%Y-%m-%dT%H:%M:%fZ', 'now')`,
		c.ID, c.TMDBID, c.Title, c.Overview, c.PosterURL, boolToInt(c.Monitored), c.RootFolderID, c.ProfileID,
	)
	if err != nil {
		return c, err
	}
	_ = s.db.QueryRowContext(ctx, `SELECT id FROM collections WHERE tmdb_id = ?`, c.TMDBID).Scan(&c.ID)
	return c, nil
}

func (s *Store) CreateMediaItem(ctx context.Context, m domain.MediaItem) (domain.MediaItem, error) {
	if m.ID == "" {
		m.ID = "med-" + uuid.NewString()[:8]
	}
	if m.SortTitle == "" {
		m.SortTitle = strings.ToLower(m.Title)
	}
	if m.ProfileID == "" {
		m.ProfileID = "prof-hd-2gb-hr"
	}
	m.MinimumAvailability = domain.NormalizeAvailability(m.MinimumAvailability)
	if m.MetadataJSON == "" {
		m.MetadataJSON = "{}"
	}
	var yearVal, runtimeVal, tmdbVal, tvdbVal, lastSearch any
	if m.Year > 0 {
		yearVal = m.Year
	}
	if m.RuntimeMinutes > 0 {
		runtimeVal = m.RuntimeMinutes
	}
	if m.TMDBID > 0 {
		tmdbVal = m.TMDBID
	}
	if m.TVDBID > 0 {
		tvdbVal = m.TVDBID
	}
	if m.LastSearchedAt != nil {
		lastSearch = m.LastSearchedAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO media_items(
			id, media_type, title, sort_title, year, runtime_minutes,
			tmdb_id, tvdb_id, imdb_id, collection_id, root_folder_id,
			folder_path, profile_id, monitored, minimum_availability,
			in_cinemas_date, digital_release_date, physical_release_date, last_searched_at,
			adopted_in_place, write_nfo, metadata_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?)`,
		m.ID, string(m.MediaType), m.Title, m.SortTitle, yearVal, runtimeVal,
		tmdbVal, tvdbVal, m.IMDBID, m.CollectionID, m.RootFolderID,
		m.FolderPath, m.ProfileID, boolToInt(m.Monitored), string(m.MinimumAvailability),
		m.InCinemasDate, m.DigitalReleaseDate, m.PhysicalReleaseDate, lastSearch,
		boolToInt(m.AdoptedInPlace), boolToInt(m.WriteNFO), m.MetadataJSON,
	)
	return m, err
}

func (s *Store) UpdateMediaItem(ctx context.Context, m domain.MediaItem) (domain.MediaItem, error) {
	m.MinimumAvailability = domain.NormalizeAvailability(m.MinimumAvailability)
	var runtimeVal, lastSearch any
	if m.RuntimeMinutes > 0 {
		runtimeVal = m.RuntimeMinutes
	}
	if m.LastSearchedAt != nil {
		lastSearch = m.LastSearchedAt.UTC().Format(time.RFC3339Nano)
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE media_items SET
			profile_id = ?, monitored = ?, minimum_availability = ?,
			in_cinemas_date = NULLIF(?, ''), digital_release_date = NULLIF(?, ''),
			physical_release_date = NULLIF(?, ''), last_searched_at = ?,
			runtime_minutes = COALESCE(?, runtime_minutes), write_nfo = ?,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
		WHERE id = ?`,
		m.ProfileID, boolToInt(m.Monitored), string(m.MinimumAvailability),
		m.InCinemasDate, m.DigitalReleaseDate, m.PhysicalReleaseDate, lastSearch,
		runtimeVal, boolToInt(m.WriteNFO), m.ID,
	)
	if err != nil {
		return m, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return m, ErrNotFound
	}
	return s.GetMediaItem(ctx, m.ID)
}

func (s *Store) TouchMediaLastSearched(ctx context.Context, id string, ts time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE media_items SET last_searched_at = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
		WHERE id = ?`, ts.UTC().Format(time.RFC3339Nano), id)
	return err
}

func scanMediaItem(scan func(dest ...any) error) (domain.MediaItem, error) {
	var m domain.MediaItem
	var mt string
	var year, runtime, tmdb, tvdb sql.NullInt64
	var imdb, colID, minAvail, inCin, digRel, physRel, lastSearch sql.NullString
	var mon, adopted, nfo int
	err := scan(
		&m.ID, &mt, &m.Title, &m.SortTitle, &year, &runtime, &tmdb, &tvdb, &imdb,
		&colID, &m.RootFolderID, &m.FolderPath, &m.ProfileID, &mon, &minAvail,
		&inCin, &digRel, &physRel, &lastSearch, &adopted, &nfo, &m.MetadataJSON,
	)
	if err != nil {
		return m, err
	}
	m.MediaType = domain.MediaType(mt)
	if year.Valid {
		m.Year = int(year.Int64)
	}
	if runtime.Valid {
		m.RuntimeMinutes = int(runtime.Int64)
	}
	if tmdb.Valid {
		m.TMDBID = int(tmdb.Int64)
	}
	if tvdb.Valid {
		m.TVDBID = int(tvdb.Int64)
	}
	m.IMDBID = imdb.String
	m.CollectionID = colID.String
	m.Monitored = mon == 1
	m.MinimumAvailability = domain.NormalizeAvailability(domain.AvailabilityStatus(minAvail.String))
	m.InCinemasDate = inCin.String
	m.DigitalReleaseDate = digRel.String
	m.PhysicalReleaseDate = physRel.String
	if lastSearch.Valid {
		if t, err := time.Parse(time.RFC3339Nano, lastSearch.String); err == nil {
			m.LastSearchedAt = &t
		}
	}
	m.AdoptedInPlace = adopted == 1
	m.WriteNFO = nfo == 1
	return m, nil
}

const mediaItemSelectCols = `id, media_type, title, sort_title, year, runtime_minutes, tmdb_id, tvdb_id, imdb_id,
		       collection_id, root_folder_id, folder_path, profile_id, monitored, minimum_availability,
		       in_cinemas_date, digital_release_date, physical_release_date, last_searched_at,
		       adopted_in_place, write_nfo, metadata_json`

func (s *Store) GetMediaItem(ctx context.Context, id string) (domain.MediaItem, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+mediaItemSelectCols+` FROM media_items WHERE id = ?`, id)
	m, err := scanMediaItem(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

func (s *Store) FindMediaItemByExternalID(ctx context.Context, mediaType domain.MediaType, tmdbID, tvdbID int) (domain.MediaItem, error) {
	var row *sql.Row
	if tmdbID > 0 {
		row = s.db.QueryRowContext(ctx, `SELECT `+mediaItemSelectCols+` FROM media_items WHERE media_type = ? AND tmdb_id = ?`, string(mediaType), tmdbID)
	} else {
		row = s.db.QueryRowContext(ctx, `SELECT `+mediaItemSelectCols+` FROM media_items WHERE media_type = ? AND tvdb_id = ?`, string(mediaType), tvdbID)
	}
	m, err := scanMediaItem(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

func (s *Store) ListMediaItems(ctx context.Context) ([]domain.MediaItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+mediaItemSelectCols+` FROM media_items ORDER BY sort_title ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.MediaItem
	for rows.Next() {
		m, err := scanMediaItem(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// EnrichMediaItems populates availability_status, library_status, and has_file in O(1) batch SQL queries.
func (s *Store) EnrichMediaItems(ctx context.Context, items []domain.MediaItem) ([]domain.MediaItem, error) {
	if len(items) == 0 {
		return items, nil
	}
	fileCounts := map[string]int{}
	if rows, err := s.db.QueryContext(ctx, `SELECT media_item_id, COUNT(*) FROM media_files GROUP BY media_item_id`); err == nil {
		for rows.Next() {
			var id string
			var cnt int
			if rows.Scan(&id, &cnt) == nil {
				fileCounts[id] = cnt
			}
		}
		_ = rows.Close()
	}
	activeDLs := map[string]bool{}
	if rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT media_item_id FROM downloads WHERE media_item_id IS NOT NULL AND status IN ('queued','fetching_metadata','downloading','verifying','unpacking','importing')`); err == nil {
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				activeDLs[id] = true
			}
		}
		_ = rows.Close()
	}
	now := time.Now().UTC()
	for i := range items {
		m := &items[i]
		m.MinimumAvailability = domain.NormalizeAvailability(m.MinimumAvailability)
		m.HasFile = fileCounts[m.ID] > 0
		if m.MediaType == domain.MediaTypeMovie {
			m.AvailabilityStatus = domain.ComputeMovieAvailability(*m, now)
			switch {
			case m.HasFile:
				m.LibraryStatus = domain.LibraryStatusAvailable
			case activeDLs[m.ID]:
				m.LibraryStatus = domain.LibraryStatusDownloading
			case !domain.IsMovieAvailableForDownload(*m, now):
				m.LibraryStatus = domain.LibraryStatusUnreleased
			default:
				m.LibraryStatus = domain.LibraryStatusMissing
			}
		} else {
			m.AvailabilityStatus = domain.AvailabilityReleased
			switch {
			case m.HasFile:
				m.LibraryStatus = domain.LibraryStatusAvailable
			case activeDLs[m.ID]:
				m.LibraryStatus = domain.LibraryStatusDownloading
			default:
				m.LibraryStatus = domain.LibraryStatusMissing
			}
		}
	}
	return items, nil
}

func (s *Store) EnrichMediaItem(ctx context.Context, m domain.MediaItem) domain.MediaItem {
	list, _ := s.EnrichMediaItems(ctx, []domain.MediaItem{m})
	if len(list) == 1 {
		return list[0]
	}
	return m
}

func (s *Store) DeleteMediaItem(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM media_items WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Episodes ---

func (s *Store) UpsertEpisode(ctx context.Context, ep domain.Episode) (domain.Episode, error) {
	if ep.ID == "" {
		ep.ID = "ep-" + uuid.NewString()[:8]
	}
	if ep.MetadataJSON == "" {
		ep.MetadataJSON = "{}"
	}
	var tvdbEp, runtimeVal any
	if ep.TVDBEpisodeID > 0 {
		tvdbEp = ep.TVDBEpisodeID
	}
	if ep.RuntimeMinutes > 0 {
		runtimeVal = ep.RuntimeMinutes
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO episodes(id, series_id, tvdb_episode_id, season_number, episode_number, title, air_date, runtime_minutes, monitored, metadata_json)
		VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?)
		ON CONFLICT(series_id, season_number, episode_number) DO UPDATE SET
			title=excluded.title, air_date=excluded.air_date, runtime_minutes=excluded.runtime_minutes,
			monitored=excluded.monitored, metadata_json=excluded.metadata_json`,
		ep.ID, ep.SeriesID, tvdbEp, ep.SeasonNumber, ep.EpisodeNumber, ep.Title, ep.AirDate, runtimeVal, boolToInt(ep.Monitored), ep.MetadataJSON,
	)
	if err != nil {
		return ep, err
	}
	_ = s.db.QueryRowContext(ctx, `SELECT id FROM episodes WHERE series_id = ? AND season_number = ? AND episode_number = ?`,
		ep.SeriesID, ep.SeasonNumber, ep.EpisodeNumber).Scan(&ep.ID)
	return ep, nil
}

func (s *Store) ListEpisodes(ctx context.Context, seriesID string) ([]domain.Episode, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, series_id, tvdb_episode_id, season_number, episode_number, title, air_date, runtime_minutes, monitored, metadata_json
		FROM episodes WHERE series_id = ? ORDER BY season_number ASC, episode_number ASC`, seriesID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Episode
	for rows.Next() {
		var ep domain.Episode
		var tvdbEp, rt sql.NullInt64
		var airDate sql.NullString
		var mon int
		if err := rows.Scan(&ep.ID, &ep.SeriesID, &tvdbEp, &ep.SeasonNumber, &ep.EpisodeNumber, &ep.Title, &airDate, &rt, &mon, &ep.MetadataJSON); err != nil {
			return nil, err
		}
		if tvdbEp.Valid {
			ep.TVDBEpisodeID = int(tvdbEp.Int64)
		}
		if rt.Valid {
			ep.RuntimeMinutes = int(rt.Int64)
		}
		ep.AirDate = airDate.String
		ep.Monitored = mon == 1
		out = append(out, ep)
	}
	return out, rows.Err()
}

// --- Media Files & Subtitles ---

func (s *Store) UpsertMediaFile(ctx context.Context, mf domain.MediaFile) (domain.MediaFile, error) {
	if mf.ID == "" {
		mf.ID = "mf-" + uuid.NewString()[:8]
	}
	if mf.Quality == "" {
		mf.Quality = "unknown"
	}
	if mf.Resolution == "" {
		mf.Resolution = "unknown"
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO media_files(
			id, media_item_id, episode_id, relative_path, absolute_path, size_bytes,
			sha256, quality, resolution, source_protocol, adopted_in_place, nfo_path
		) VALUES (?, ?, NULLIF(?, ''), ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, NULLIF(?, ''))
		ON CONFLICT(absolute_path) DO UPDATE SET
			media_item_id=excluded.media_item_id,
			episode_id=COALESCE(excluded.episode_id, media_files.episode_id),
			size_bytes=excluded.size_bytes,
			sha256=COALESCE(excluded.sha256, media_files.sha256),
			quality=excluded.quality,
			resolution=excluded.resolution,
			nfo_path=COALESCE(excluded.nfo_path, media_files.nfo_path),
			updated_at=strftime('%Y-%m-%dT%H:%M:%fZ', 'now')`,
		mf.ID, mf.MediaItemID, mf.EpisodeID, mf.RelativePath, mf.AbsolutePath, mf.SizeBytes,
		mf.SHA256, mf.Quality, mf.Resolution, string(mf.SourceProtocol), boolToInt(mf.AdoptedInPlace), mf.NFOPath,
	)
	if err != nil {
		return mf, err
	}
	_ = s.db.QueryRowContext(ctx, `SELECT id FROM media_files WHERE absolute_path = ?`, mf.AbsolutePath).Scan(&mf.ID)
	return mf, nil
}

func (s *Store) ListAllMediaFiles(ctx context.Context) ([]domain.MediaFile, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, media_item_id, episode_id, relative_path, absolute_path, size_bytes,
		       sha256, quality, resolution, source_protocol, adopted_in_place, nfo_path
		FROM media_files ORDER BY size_bytes DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.MediaFile
	for rows.Next() {
		var mf domain.MediaFile
		var epID, sha, proto, nfo sql.NullString
		var adopted int
		if err := rows.Scan(&mf.ID, &mf.MediaItemID, &epID, &mf.RelativePath, &mf.AbsolutePath, &mf.SizeBytes,
			&sha, &mf.Quality, &mf.Resolution, &proto, &adopted, &nfo); err != nil {
			return nil, err
		}
		mf.EpisodeID = epID.String
		mf.SHA256 = sha.String
		mf.SourceProtocol = domain.Protocol(proto.String)
		mf.AdoptedInPlace = adopted == 1
		mf.NFOPath = nfo.String
		out = append(out, mf)
	}
	return out, rows.Err()
}

func (s *Store) ListMediaFiles(ctx context.Context, mediaItemID string) ([]domain.MediaFile, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, media_item_id, episode_id, relative_path, absolute_path, size_bytes,
		       sha256, quality, resolution, source_protocol, adopted_in_place, nfo_path
		FROM media_files WHERE media_item_id = ? ORDER BY absolute_path ASC`, mediaItemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.MediaFile
	for rows.Next() {
		var mf domain.MediaFile
		var epID, sha, proto, nfo sql.NullString
		var adopted int
		if err := rows.Scan(&mf.ID, &mf.MediaItemID, &epID, &mf.RelativePath, &mf.AbsolutePath, &mf.SizeBytes,
			&sha, &mf.Quality, &mf.Resolution, &proto, &adopted, &nfo); err != nil {
			return nil, err
		}
		mf.EpisodeID = epID.String
		mf.SHA256 = sha.String
		mf.SourceProtocol = domain.Protocol(proto.String)
		mf.AdoptedInPlace = adopted == 1
		mf.NFOPath = nfo.String
		out = append(out, mf)
	}
	return out, rows.Err()
}

func (s *Store) UpdateMediaFilePath(ctx context.Context, id, relPath, absPath string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE media_files SET relative_path = ?, absolute_path = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
		WHERE id = ?`, relPath, absPath, id)
	return err
}

func (s *Store) DeleteMediaFile(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM media_files WHERE id = ?`, id)
	return err
}

func (s *Store) AddSubtitle(ctx context.Context, sub domain.Subtitle) (domain.Subtitle, error) {
	if sub.ID == "" {
		sub.ID = "sub-" + uuid.NewString()[:8]
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT OR REPLACE INTO subtitles(id, media_file_id, provider, language, forced, hearing_impaired, file_path)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		sub.ID, sub.MediaFileID, sub.Provider, sub.Language, boolToInt(sub.Forced), boolToInt(sub.HearingImpaired), sub.FilePath,
	)
	return sub, err
}

func (s *Store) ListSubtitles(ctx context.Context, mediaFileID string) ([]domain.Subtitle, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, media_file_id, provider, language, forced, hearing_impaired, file_path
		FROM subtitles WHERE media_file_id = ?`, mediaFileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Subtitle
	for rows.Next() {
		var sub domain.Subtitle
		var forced, hi int
		if err := rows.Scan(&sub.ID, &sub.MediaFileID, &sub.Provider, &sub.Language, &forced, &hi, &sub.FilePath); err != nil {
			return nil, err
		}
		sub.Forced = forced == 1
		sub.HearingImpaired = hi == 1
		out = append(out, sub)
	}
	return out, rows.Err()
}

// --- Indexers ---

func (s *Store) UpsertIndexer(ctx context.Context, idx domain.Indexer) (domain.Indexer, error) {
	if idx.ID == "" {
		idx.ID = "idx-" + uuid.NewString()[:8]
	}
	if idx.ConfigJSON == "" {
		idx.ConfigJSON = "{}"
	}
	if idx.Priority <= 0 {
		idx.Priority = 50
	}
	if idx.TimeoutMS <= 0 {
		idx.TimeoutMS = 15000
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO indexers(id, name, kind, protocol, enabled, base_url, priority, timeout_ms, config_json, secret_ref)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''))
		ON CONFLICT(id) DO UPDATE SET
			name=excluded.name, kind=excluded.kind, protocol=excluded.protocol, enabled=excluded.enabled,
			base_url=excluded.base_url, priority=excluded.priority, timeout_ms=excluded.timeout_ms,
			config_json=excluded.config_json, secret_ref=excluded.secret_ref,
			updated_at=strftime('%Y-%m-%dT%H:%M:%fZ', 'now')`,
		idx.ID, idx.Name, idx.Kind, string(idx.Protocol), boolToInt(idx.Enabled),
		idx.BaseURL, idx.Priority, idx.TimeoutMS, idx.ConfigJSON, idx.SecretRef,
	)
	return idx, err
}

func (s *Store) ListIndexers(ctx context.Context) ([]domain.Indexer, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, kind, protocol, enabled, base_url, priority, timeout_ms, config_json, secret_ref
		FROM indexers ORDER BY priority ASC, name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Indexer
	for rows.Next() {
		var idx domain.Indexer
		var proto string
		var enabled int
		var secretRef sql.NullString
		if err := rows.Scan(&idx.ID, &idx.Name, &idx.Kind, &proto, &enabled, &idx.BaseURL, &idx.Priority, &idx.TimeoutMS, &idx.ConfigJSON, &secretRef); err != nil {
			return nil, err
		}
		idx.Protocol = domain.Protocol(proto)
		idx.Enabled = enabled == 1
		idx.SecretRef = secretRef.String
		out = append(out, idx)
	}
	return out, rows.Err()
}

// --- Downloads, TorrentFileMaps & Blocklist ---

func (s *Store) UpsertDownload(ctx context.Context, d domain.Download) (domain.Download, error) {
	if d.ID == "" {
		d.ID = "dl-" + uuid.NewString()[:8]
	}
	var lastProg, metaStart, hbAt, nextRetry any
	if d.LastProgressAt != nil {
		lastProg = d.LastProgressAt.UTC().Format(time.RFC3339Nano)
	}
	if d.MetadataStartedAt != nil {
		metaStart = d.MetadataStartedAt.UTC().Format(time.RFC3339Nano)
	}
	if d.HeartbeatAt != nil {
		hbAt = d.HeartbeatAt.UTC().Format(time.RFC3339Nano)
	}
	if d.NextRetryAt != nil {
		nextRetry = d.NextRetryAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO downloads(
			id, media_item_id, episode_id, indexer_id, protocol, release_id, release_title, download_url, info_hash,
			status, progress_pct, bytes_total, bytes_done, bytes_uploaded, seed_ratio,
			staging_path, partfile_path, metainfo_path, last_progress_at, metadata_started_at,
			heartbeat_at, worker_lease_id, recovery_attempts, next_retry_at,
			error_code, error_message
		) VALUES (?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, NULLIF(?, ''), ?, ?, NULLIF(?, ''), NULLIF(?, ''))
		ON CONFLICT(id) DO UPDATE SET
			download_url=COALESCE(NULLIF(excluded.download_url, ''), downloads.download_url),
			info_hash=COALESCE(NULLIF(excluded.info_hash, ''), downloads.info_hash),
			status=excluded.status, progress_pct=excluded.progress_pct, bytes_total=excluded.bytes_total,
			bytes_done=excluded.bytes_done, bytes_uploaded=excluded.bytes_uploaded, seed_ratio=excluded.seed_ratio,
			staging_path=excluded.staging_path, partfile_path=excluded.partfile_path,
			metainfo_path=COALESCE(NULLIF(excluded.metainfo_path, ''), downloads.metainfo_path),
			last_progress_at=excluded.last_progress_at, metadata_started_at=excluded.metadata_started_at,
			heartbeat_at=excluded.heartbeat_at, worker_lease_id=excluded.worker_lease_id,
			recovery_attempts=excluded.recovery_attempts, next_retry_at=excluded.next_retry_at,
			error_code=excluded.error_code, error_message=excluded.error_message,
			updated_at=strftime('%Y-%m-%dT%H:%M:%fZ', 'now')`,
		d.ID, d.MediaItemID, d.EpisodeID, d.IndexerID, string(d.Protocol), d.ReleaseID, d.ReleaseTitle, d.DownloadURL, d.InfoHash,
		string(d.Status), d.ProgressPct, d.BytesTotal, d.BytesDone, d.BytesUploaded, d.SeedRatio,
		d.StagingPath, d.PartfilePath, d.MetaInfoPath, lastProg, metaStart,
		hbAt, d.WorkerLeaseID, d.RecoveryAttempts, nextRetry,
		d.ErrorCode, domain.RedactSecrets(d.ErrorMessage),
	)
	return d, err
}

// ClaimDownload atomically leases a queued download for leaseID only if it is unowned and
// its backoff window (next_retry_at) has elapsed, preventing duplicate execution across workers.
func (s *Store) ClaimDownload(ctx context.Context, downloadID, leaseID string, now time.Time) (bool, error) {
	nowISO := now.UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `
		UPDATE downloads
		SET worker_lease_id = ?, heartbeat_at = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
		WHERE id = ?
		  AND status = 'queued'
		  AND (worker_lease_id IS NULL OR worker_lease_id = '')
		  AND (next_retry_at IS NULL OR next_retry_at = '' OR next_retry_at <= ?)`,
		leaseID, nowISO, downloadID, nowISO,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// UpdateDownloadProgress persists durable progress and heartbeat for a leased download.
func (s *Store) UpdateDownloadProgress(ctx context.Context, downloadID, leaseID string, bytesDone, bytesTotal int64, progressPct float64, lastProgressAt *time.Time, heartbeatAt time.Time) error {
	var lp any
	if lastProgressAt != nil {
		lp = lastProgressAt.UTC().Format(time.RFC3339Nano)
	}
	hb := heartbeatAt.UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
		UPDATE downloads
		SET bytes_done = ?, bytes_total = CASE WHEN ? > 0 THEN ? ELSE bytes_total END,
		    progress_pct = ?, last_progress_at = COALESCE(?, last_progress_at),
		    heartbeat_at = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
		WHERE id = ? AND (worker_lease_id = ? OR worker_lease_id IS NULL OR worker_lease_id = '')`,
		bytesDone, bytesTotal, bytesTotal, progressPct, lp, hb, downloadID, leaseID,
	)
	return err
}

// BlocklistDownloadTx atomically transitions downloads.status='blocklisted', clears worker lease,
// inserts the blocklist entry, and appends the download.blocklisted_fallthrough event in one SQLite TX (ADV-23).
func (s *Store) BlocklistDownloadTx(ctx context.Context, d domain.Download, b domain.BlocklistEntry, payload map[string]any) error {
	if b.ID == "" {
		b.ID = "bl-" + uuid.NewString()[:8]
	}
	evID := "ev-" + uuid.NewString()[:8]
	now := time.Now().UTC()
	pBytes, _ := json.Marshal(payload)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
		UPDATE downloads
		SET status = 'blocklisted', worker_lease_id = NULL, next_retry_at = NULL,
		    heartbeat_at = ?, error_code = NULLIF(?, ''), error_message = NULLIF(?, ''),
		    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
		WHERE id = ?`,
		now.Format(time.RFC3339Nano), d.ErrorCode, domain.RedactSecrets(d.ErrorMessage), d.ID,
	)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO blocklist(id, media_item_id, episode_id, protocol, release_id, info_hash, release_title, reason)
		VALUES (?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''), ?, ?)`,
		b.ID, b.MediaItemID, b.EpisodeID, string(b.Protocol), b.ReleaseID, b.InfoHash, b.ReleaseTitle, b.Reason,
	)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO events(event_id, event_type, entity_type, entity_id, payload_json, created_at)
		VALUES (?, 'download.blocklisted_fallthrough', 'download', ?, ?, ?)`,
		evID, d.ID, string(pBytes), now.Format(time.RFC3339Nano),
	)
	if err != nil {
		return err
	}
	seq, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return err
	}

	ev := domain.DomainEvent{
		Seq: seq, EventID: evID, EventType: "download.blocklisted_fallthrough",
		EntityType: "download", EntityID: d.ID, Timestamp: now, Payload: payload,
	}
	s.subMu.RLock()
	for ch := range s.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
	s.subMu.RUnlock()
	return nil
}

// FindBlocklistReason returns the blocklist reason if (protocol, releaseID) is already blocklisted.
func (s *Store) FindBlocklistReason(ctx context.Context, protocol domain.Protocol, releaseID string) (string, bool, error) {
	if releaseID == "" {
		return "", false, nil
	}
	var reason string
	err := s.db.QueryRowContext(ctx, `
		SELECT reason FROM blocklist WHERE protocol = ? AND release_id = ? LIMIT 1`,
		string(protocol), releaseID,
	).Scan(&reason)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return reason, true, nil
}

func (s *Store) FindDownloadByInfoHash(ctx context.Context, infoHash string) (domain.Download, error) {
	dls, err := s.ListDownloads(ctx)
	if err != nil {
		return domain.Download{}, err
	}
	ih := strings.ToLower(strings.TrimSpace(infoHash))
	for _, d := range dls {
		if strings.EqualFold(d.InfoHash, ih) {
			return d, nil
		}
	}
	return domain.Download{}, ErrNotFound
}

func (s *Store) ListDownloads(ctx context.Context) ([]domain.Download, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT d.id, d.media_item_id, d.episode_id, d.indexer_id, d.protocol, d.release_id, d.release_title, d.download_url, d.info_hash,
		       d.status, d.progress_pct, d.bytes_total, d.bytes_done, d.bytes_uploaded, d.seed_ratio,
		       d.staging_path, d.partfile_path, d.metainfo_path, d.last_progress_at, d.metadata_started_at,
		       d.heartbeat_at, d.worker_lease_id, d.recovery_attempts, d.next_retry_at, d.updated_at,
		       d.error_code, d.error_message,
		       EXISTS(SELECT 1 FROM torrent_file_maps m WHERE m.download_id = d.id AND m.storage_kind = 'library_relocated')
		FROM downloads d ORDER BY d.created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Download
	for rows.Next() {
		var d domain.Download
		var mediaID, epID, idxID, dlURL, infoHash, staging, partfile, metainfoPath, lastProg, metaStart, hbAt, leaseID, nextRetry, updAt, errCode, errMsg sql.NullString
		var proto, status string
		var relocated int
		if err := rows.Scan(
			&d.ID, &mediaID, &epID, &idxID, &proto, &d.ReleaseID, &d.ReleaseTitle, &dlURL, &infoHash,
			&status, &d.ProgressPct, &d.BytesTotal, &d.BytesDone, &d.BytesUploaded, &d.SeedRatio,
			&staging, &partfile, &metainfoPath, &lastProg, &metaStart,
			&hbAt, &leaseID, &d.RecoveryAttempts, &nextRetry, &updAt,
			&errCode, &errMsg, &relocated,
		); err != nil {
			return nil, err
		}
		d.MediaItemID = mediaID.String
		d.EpisodeID = epID.String
		d.IndexerID = idxID.String
		d.Protocol = domain.Protocol(proto)
		d.DownloadURL = dlURL.String
		d.InfoHash = infoHash.String
		d.Status = domain.DownloadStatus(status)
		d.StagingPath = staging.String
		d.PartfilePath = partfile.String
		d.MetaInfoPath = metainfoPath.String
		d.WorkerLeaseID = leaseID.String
		d.ErrorCode = errCode.String
		d.ErrorMessage = errMsg.String
		d.ZeroDuplicationRelocated = relocated == 1
		if lastProg.Valid {
			if t, err := time.Parse(time.RFC3339Nano, lastProg.String); err == nil {
				d.LastProgressAt = &t
			}
		}
		if metaStart.Valid {
			if t, err := time.Parse(time.RFC3339Nano, metaStart.String); err == nil {
				d.MetadataStartedAt = &t
			}
		}
		if hbAt.Valid {
			if t, err := time.Parse(time.RFC3339Nano, hbAt.String); err == nil {
				d.HeartbeatAt = &t
			}
		}
		if nextRetry.Valid {
			if t, err := time.Parse(time.RFC3339Nano, nextRetry.String); err == nil {
				d.NextRetryAt = &t
			}
		}
		if updAt.Valid {
			if t, err := time.Parse(time.RFC3339Nano, updAt.String); err == nil {
				d.UpdatedAt = &t
			}
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) DeleteDownload(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM downloads WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpsertTorrentFileMap(ctx context.Context, m domain.TorrentFileMap) error {
	if m.ID == "" {
		m.ID = "tfm-" + uuid.NewString()[:8]
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO torrent_file_maps(
			id, download_id, torrent_file_index, torrent_rel_path, torrent_byte_offset,
			torrent_byte_length, storage_kind, disk_path, partfile_offset, media_file_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, NULLIF(?, ''))
		ON CONFLICT(download_id, torrent_file_index) DO UPDATE SET
			storage_kind=excluded.storage_kind, disk_path=excluded.disk_path,
			partfile_offset=excluded.partfile_offset, media_file_id=excluded.media_file_id`,
		m.ID, m.DownloadID, m.TorrentFileIndex, m.TorrentRelPath, m.TorrentByteOffset,
		m.TorrentByteLength, m.StorageKind, m.DiskPath, m.PartfileOffset, m.MediaFileID,
	)
	return err
}

func (s *Store) ListTorrentFileMaps(ctx context.Context, downloadID string) ([]domain.TorrentFileMap, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, download_id, torrent_file_index, torrent_rel_path, torrent_byte_offset,
		       torrent_byte_length, storage_kind, disk_path, partfile_offset, media_file_id
		FROM torrent_file_maps WHERE download_id = ? ORDER BY torrent_file_index ASC`, downloadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.TorrentFileMap
	for rows.Next() {
		var m domain.TorrentFileMap
		var diskPath, mfID sql.NullString
		if err := rows.Scan(&m.ID, &m.DownloadID, &m.TorrentFileIndex, &m.TorrentRelPath,
			&m.TorrentByteOffset, &m.TorrentByteLength, &m.StorageKind, &diskPath, &m.PartfileOffset, &mfID); err != nil {
			return nil, err
		}
		m.DiskPath = diskPath.String
		m.MediaFileID = mfID.String
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) AddBlocklist(ctx context.Context, b domain.BlocklistEntry) error {
	if b.ID == "" {
		b.ID = "bl-" + uuid.NewString()[:8]
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO blocklist(id, media_item_id, episode_id, protocol, release_id, info_hash, release_title, reason)
		VALUES (?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''), ?, ?)`,
		b.ID, b.MediaItemID, b.EpisodeID, string(b.Protocol), b.ReleaseID, b.InfoHash, b.ReleaseTitle, b.Reason,
	)
	return err
}

func (s *Store) IsBlocklisted(ctx context.Context, protocol domain.Protocol, releaseID string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM blocklist WHERE protocol = ? AND release_id = ?)`,
		string(protocol), releaseID).Scan(&exists)
	return exists == 1, err
}

// ListBlocklistedKeys returns a lookup set of all blocklisted release_ids and info_hashes.
func (s *Store) ListBlocklistedKeys(ctx context.Context, mediaItemID string) (map[string]bool, error) {
	q := `SELECT release_id, info_hash FROM blocklist`
	var args []any
	if mediaItemID != "" {
		q += ` WHERE media_item_id = ? OR media_item_id IS NULL`
		args = append(args, mediaItemID)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var relID string
		var ih sql.NullString
		if err := rows.Scan(&relID, &ih); err != nil {
			return nil, err
		}
		if relID != "" {
			out[relID] = true
		}
		if ih.Valid && ih.String != "" {
			out[ih.String] = true
		}
	}
	return out, rows.Err()
}

// HasActiveDownload returns true if a media item (or episode) currently has an in-progress download.
func (s *Store) HasActiveDownload(ctx context.Context, mediaItemID, episodeID string) (bool, error) {
	var exists int
	var err error
	if episodeID != "" {
		err = s.db.QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM downloads
			WHERE media_item_id = ? AND episode_id = ?
			  AND status IN ('queued','fetching_metadata','downloading','verifying','unpacking','importing','paused_vpn_down'))`,
			mediaItemID, episodeID).Scan(&exists)
	} else {
		err = s.db.QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM downloads
			WHERE media_item_id = ? AND (episode_id IS NULL OR episode_id = '')
			  AND status IN ('queued','fetching_metadata','downloading','verifying','unpacking','importing','paused_vpn_down'))`,
			mediaItemID).Scan(&exists)
	}
	return exists == 1, err
}

func migrateBlocklistReasons(db *sql.DB) error {
	var tableSQL string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='blocklist'`).Scan(&tableSQL); err != nil {
		return nil
	}
	if strings.Contains(tableSQL, "nntp_missing_article") {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmts := []string{
		`CREATE TABLE blocklist_new (
			id TEXT PRIMARY KEY,
			media_item_id TEXT REFERENCES media_items(id) ON DELETE CASCADE,
			episode_id TEXT REFERENCES episodes(id) ON DELETE CASCADE,
			protocol TEXT NOT NULL CHECK (protocol IN ('usenet', 'bittorrent')),
			release_id TEXT NOT NULL,
			info_hash TEXT,
			release_title TEXT NOT NULL,
			reason TEXT NOT NULL CHECK (reason IN (
				'zero_seeders', 'metadata_stuck', 'no_progress_stall',
				'poison_file', 'password_protected', 'fake_extension',
				'par2_unrepairable', 'nntp_missing_article', 'unpack_failed', 'manual'
			)),
			created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
			UNIQUE (protocol, release_id)
		)`,
		`INSERT INTO blocklist_new(id, media_item_id, episode_id, protocol, release_id, info_hash, release_title, reason, created_at)
		 SELECT id, media_item_id, episode_id, protocol, release_id, info_hash, release_title, reason, created_at FROM blocklist`,
		`DROP TABLE blocklist`,
		`ALTER TABLE blocklist_new RENAME TO blocklist`,
		`CREATE INDEX IF NOT EXISTS idx_blocklist_item ON blocklist(media_item_id, episode_id)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// --- Recycle Bin ---

func (s *Store) AddRecycleEntry(ctx context.Context, r domain.RecycleEntry) (domain.RecycleEntry, error) {
	if r.ID == "" {
		r.ID = "rec-" + uuid.NewString()[:8]
	}
	if r.RecycledAt.IsZero() {
		r.RecycledAt = time.Now().UTC()
	}
	compJSON, _ := json.Marshal(r.CompanionPaths)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO recycle_entries(id, root_folder_id, media_item_id, episode_id, original_path, recycled_path, companion_paths_json, reason, recycled_at, expires_at)
		VALUES (?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, ?)`,
		r.ID, r.RootFolderID, r.MediaItemID, r.EpisodeID, r.OriginalPath, r.RecycledPath,
		string(compJSON), r.Reason, r.RecycledAt.UTC().Format(time.RFC3339Nano), r.ExpiresAt.UTC().Format(time.RFC3339Nano),
	)
	return r, err
}

func (s *Store) ListRecycleEntries(ctx context.Context) ([]domain.RecycleEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, root_folder_id, media_item_id, episode_id, original_path, recycled_path, companion_paths_json, reason, recycled_at, expires_at, pruned_at
		FROM recycle_entries WHERE pruned_at IS NULL ORDER BY recycled_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.RecycleEntry
	for rows.Next() {
		var r domain.RecycleEntry
		var mediaID, epID, compJSON, recAt, expAt string
		var mediaNull, epNull, prunedNull sql.NullString
		if err := rows.Scan(&r.ID, &r.RootFolderID, &mediaNull, &epNull, &r.OriginalPath, &r.RecycledPath, &compJSON, &r.Reason, &recAt, &expAt, &prunedNull); err != nil {
			return nil, err
		}
		mediaID, epID = mediaNull.String, epNull.String
		r.MediaItemID = mediaID
		r.EpisodeID = epID
		_ = json.Unmarshal([]byte(compJSON), &r.CompanionPaths)
		r.RecycledAt, _ = time.Parse(time.RFC3339Nano, recAt)
		r.ExpiresAt, _ = time.Parse(time.RFC3339Nano, expAt)
		if prunedNull.Valid {
			t, _ := time.Parse(time.RFC3339Nano, prunedNull.String)
			r.PrunedAt = &t
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetRecycleEntry(ctx context.Context, id string) (domain.RecycleEntry, error) {
	var r domain.RecycleEntry
	var mediaNull, epNull, prunedNull sql.NullString
	var compJSON, recAt, expAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, root_folder_id, media_item_id, episode_id, original_path, recycled_path, companion_paths_json, reason, recycled_at, expires_at, pruned_at
		FROM recycle_entries WHERE id = ?`, id,
	).Scan(&r.ID, &r.RootFolderID, &mediaNull, &epNull, &r.OriginalPath, &r.RecycledPath, &compJSON, &r.Reason, &recAt, &expAt, &prunedNull)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	r.MediaItemID = mediaNull.String
	r.EpisodeID = epNull.String
	_ = json.Unmarshal([]byte(compJSON), &r.CompanionPaths)
	r.RecycledAt, _ = time.Parse(time.RFC3339Nano, recAt)
	r.ExpiresAt, _ = time.Parse(time.RFC3339Nano, expAt)
	if prunedNull.Valid {
		t, _ := time.Parse(time.RFC3339Nano, prunedNull.String)
		r.PrunedAt = &t
	}
	return r, nil
}

func (s *Store) MarkRecyclePruned(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE recycle_entries SET pruned_at = ? WHERE id = ?`, at.UTC().Format(time.RFC3339Nano), id)
	return err
}

// --- Idempotency Keys ---

type CachedResponse struct {
	Method        string
	Path          string
	RequestSHA256 string
	StatusCode    int
	Body          []byte
}

func (s *Store) GetIdempotency(ctx context.Context, key string) (CachedResponse, bool, error) {
	var c CachedResponse
	err := s.db.QueryRowContext(ctx, `SELECT method, path, request_sha256, status_code, response_body FROM idempotency_keys WHERE key = ?`, key).
		Scan(&c.Method, &c.Path, &c.RequestSHA256, &c.StatusCode, &c.Body)
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	if err != nil {
		return c, false, err
	}
	return c, true, nil
}

func (s *Store) SaveIdempotency(ctx context.Context, key string, c CachedResponse) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO idempotency_keys(key, method, path, request_sha256, status_code, response_body)
		VALUES (?, ?, ?, ?, ?, ?)`,
		key, c.Method, c.Path, c.RequestSHA256, c.StatusCode, c.Body,
	)
	return err
}

// --- Events & Live Pub/Sub ---

func (s *Store) EmitEvent(ctx context.Context, eventType, entityType, entityID string, payload map[string]any) (domain.DomainEvent, error) {
	ev := domain.DomainEvent{
		EventID:    "evt-" + uuid.NewString(),
		EventType:  eventType,
		EntityType: entityType,
		EntityID:   entityID,
		Timestamp:  time.Now().UTC(),
		Payload:    payload,
	}
	if ev.Payload == nil {
		ev.Payload = map[string]any{}
	}
	raw, _ := json.Marshal(ev.Payload)
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO events(event_id, event_type, entity_type, entity_id, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		ev.EventID, ev.EventType, ev.EntityType, ev.EntityID, string(raw), ev.Timestamp.Format(time.RFC3339Nano),
	)
	if err != nil {
		return ev, err
	}
	ev.Seq, _ = res.LastInsertId()

	s.subMu.RLock()
	for ch := range s.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
	s.subMu.RUnlock()
	return ev, nil
}

func (s *Store) SubscribeEvents() (<-chan domain.DomainEvent, func()) {
	ch := make(chan domain.DomainEvent, 64)
	s.subMu.Lock()
	s.subscribers[ch] = struct{}{}
	s.subMu.Unlock()
	return ch, func() {
		s.subMu.Lock()
		delete(s.subscribers, ch)
		close(ch)
		s.subMu.Unlock()
	}
}

func (s *Store) ListEventsSince(ctx context.Context, afterSeq int64, limit int) ([]domain.DomainEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT seq, event_id, event_type, entity_type, entity_id, payload_json, created_at
		FROM events WHERE seq > ? ORDER BY seq ASC LIMIT ?`, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.DomainEvent
	for rows.Next() {
		var ev domain.DomainEvent
		var payloadStr, ts string
		if err := rows.Scan(&ev.Seq, &ev.EventID, &ev.EventType, &ev.EntityType, &ev.EntityID, &payloadStr, &ts); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(payloadStr), &ev.Payload)
		ev.Timestamp, _ = time.Parse(time.RFC3339Nano, ts)
		out = append(out, ev)
	}
	return out, rows.Err()
}
