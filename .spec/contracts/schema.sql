-- Yarrr SQLite Schema Contract (WAL mode, foreign keys enforced)
-- Extensible media_type domain ('movie', 'series', reserved: 'book', 'music')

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
    extensions_json TEXT NOT NULL DEFAULT '{}', -- Reserved extension point for codec/HDR/audio rules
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
    config_json TEXT NOT NULL DEFAULT '{}', -- Never stores raw secrets in plaintext logs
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
