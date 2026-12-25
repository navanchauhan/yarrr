-- Anonymized golden pre-0.3.0 (v0.2.1) SQLite fixture for language-agnostic online migration verification.
-- Any Yarrr implementation (Go, Python, Bun/Node, Rust) MUST open this DB cleanly in WAL mode,
-- preserve all existing rows, add 0.3.0/0.4.0 columns online, and accept nntp_missing_article/unpack_failed.
PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;

CREATE TABLE root_folders (
    id TEXT PRIMARY KEY,
    media_type TEXT NOT NULL CHECK (media_type IN ('movie', 'series', 'book', 'music')),
    path TEXT NOT NULL UNIQUE,
    recycle_path TEXT NOT NULL,
    recycle_retention_days INTEGER NOT NULL DEFAULT 30 CHECK (recycle_retention_days >= 1),
    adopted_in_place INTEGER NOT NULL DEFAULT 1 CHECK (adopted_in_place IN (0, 1)),
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE media_profiles (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    is_default INTEGER NOT NULL DEFAULT 0,
    auto_upgrade INTEGER NOT NULL DEFAULT 0,
    primary_resolution TEXT NOT NULL DEFAULT '1080p',
    cutoff_quality TEXT NOT NULL DEFAULT 'Bluray-1080p',
    fallback_resolutions_json TEXT NOT NULL DEFAULT '["2160p"]',
    allow_auto_upgrade_to_fallback INTEGER NOT NULL DEFAULT 0,
    movie_max_mb_per_min REAL NOT NULL DEFAULT 33.3,
    tv_max_mb_per_min REAL NOT NULL DEFAULT 25.0,
    prefer_usenet_over_bittorrent INTEGER NOT NULL DEFAULT 1,
    min_seeders INTEGER NOT NULL DEFAULT 1,
    metadata_stuck_timeout_sec INTEGER NOT NULL DEFAULT 3600,
    no_progress_stall_timeout_sec INTEGER NOT NULL DEFAULT 86400,
    reject_poison_files INTEGER NOT NULL DEFAULT 1,
    subtitle_languages_json TEXT NOT NULL DEFAULT '["en"]',
    extensions_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE collections (
    id TEXT PRIMARY KEY,
    tmdb_id INTEGER NOT NULL UNIQUE,
    title TEXT NOT NULL,
    overview TEXT NOT NULL DEFAULT '',
    poster_url TEXT NOT NULL DEFAULT '',
    monitored INTEGER NOT NULL DEFAULT 0,
    root_folder_id TEXT REFERENCES root_folders(id) ON DELETE RESTRICT,
    profile_id TEXT REFERENCES media_profiles(id) ON DELETE RESTRICT,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE media_items (
    id TEXT PRIMARY KEY,
    media_type TEXT NOT NULL CHECK (media_type IN ('movie', 'series', 'book', 'music')),
    title TEXT NOT NULL,
    sort_title TEXT NOT NULL,
    year INTEGER,
    runtime_minutes INTEGER,
    tmdb_id INTEGER,
    tvdb_id INTEGER,
    imdb_id TEXT,
    collection_id TEXT REFERENCES collections(id) ON DELETE SET NULL,
    root_folder_id TEXT NOT NULL REFERENCES root_folders(id) ON DELETE RESTRICT,
    folder_path TEXT NOT NULL,
    profile_id TEXT NOT NULL REFERENCES media_profiles(id) ON DELETE RESTRICT,
    monitored INTEGER NOT NULL DEFAULT 1,
    adopted_in_place INTEGER NOT NULL DEFAULT 0,
    write_nfo INTEGER NOT NULL DEFAULT 1,
    metadata_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    UNIQUE (media_type, tmdb_id),
    UNIQUE (media_type, tvdb_id)
);

CREATE TABLE episodes (
    id TEXT PRIMARY KEY,
    series_id TEXT NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
    tvdb_episode_id INTEGER UNIQUE,
    season_number INTEGER NOT NULL,
    episode_number INTEGER NOT NULL,
    title TEXT NOT NULL DEFAULT '',
    air_date TEXT,
    runtime_minutes INTEGER,
    monitored INTEGER NOT NULL DEFAULT 1,
    metadata_json TEXT NOT NULL DEFAULT '{}',
    UNIQUE (series_id, season_number, episode_number)
);

CREATE TABLE media_files (
    id TEXT PRIMARY KEY,
    media_item_id TEXT NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
    episode_id TEXT REFERENCES episodes(id) ON DELETE CASCADE,
    relative_path TEXT NOT NULL,
    absolute_path TEXT NOT NULL UNIQUE,
    size_bytes INTEGER NOT NULL,
    sha256 TEXT,
    quality TEXT NOT NULL DEFAULT 'unknown',
    resolution TEXT NOT NULL DEFAULT 'unknown',
    source_protocol TEXT,
    adopted_in_place INTEGER NOT NULL DEFAULT 0,
    nfo_path TEXT,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE downloads (
    id TEXT PRIMARY KEY,
    media_item_id TEXT REFERENCES media_items(id) ON DELETE SET NULL,
    episode_id TEXT REFERENCES episodes(id) ON DELETE SET NULL,
    indexer_id TEXT,
    protocol TEXT NOT NULL,
    release_id TEXT NOT NULL,
    release_title TEXT NOT NULL,
    download_url TEXT,
    info_hash TEXT,
    status TEXT NOT NULL,
    progress_pct REAL NOT NULL DEFAULT 0.0,
    bytes_total INTEGER NOT NULL DEFAULT 0,
    bytes_done INTEGER NOT NULL DEFAULT 0,
    bytes_uploaded INTEGER NOT NULL DEFAULT 0,
    seed_ratio REAL NOT NULL DEFAULT 0.0,
    staging_path TEXT,
    partfile_path TEXT,
    last_progress_at TEXT,
    metadata_started_at TEXT,
    error_code TEXT,
    error_message TEXT,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE torrent_file_maps (
    id TEXT PRIMARY KEY,
    download_id TEXT NOT NULL REFERENCES downloads(id) ON DELETE CASCADE,
    torrent_file_index INTEGER NOT NULL,
    torrent_rel_path TEXT NOT NULL,
    torrent_byte_offset INTEGER NOT NULL,
    torrent_byte_length INTEGER NOT NULL,
    storage_kind TEXT NOT NULL,
    disk_path TEXT,
    media_file_id TEXT REFERENCES media_files(id) ON DELETE SET NULL,
    UNIQUE (download_id, torrent_file_index)
);

CREATE TABLE blocklist (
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
        'par2_unrepairable', 'manual'
    )),
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    UNIQUE (protocol, release_id)
);

INSERT INTO root_folders(id, media_type, path, recycle_path, recycle_retention_days, adopted_in_place)
VALUES ('rf-legacy-movies', 'movie', '/legacy/movies', '/legacy/movies/.recycle', 30, 1);

INSERT INTO media_profiles(id, name, is_default)
VALUES ('prof-hd-2gb-hr', 'HD 2GB/hr', 1);

INSERT INTO media_items(id, media_type, title, sort_title, year, runtime_minutes, tmdb_id, root_folder_id, folder_path, profile_id, monitored, adopted_in_place)
VALUES ('med-legacy-juno', 'movie', 'Juno', 'juno', 2007, 96, 7326, 'rf-legacy-movies', '/legacy/movies/Juno (2007)', 'prof-hd-2gb-hr', 1, 1);

INSERT INTO blocklist(id, media_item_id, protocol, release_id, release_title, reason)
VALUES ('bl-legacy-1', 'med-legacy-juno', 'usenet', 'legacy-pw-rel', 'Juno.2007.Encrypted', 'password_protected');
