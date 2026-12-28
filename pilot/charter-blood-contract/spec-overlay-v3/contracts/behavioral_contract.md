# Yarrr Language-Neutral Behavioral Contract (Frozen for Independent Rebuild)

This document freezes the complete externally observable contract of Yarrr at deployed baseline `b10df51547a0ae943576fcfbd258697c8efefb25`. An independent rebuilder implementing Yarrr in Blood (or any other language) MUST satisfy every requirement below using only this package (`.humans/`, `.spec/`, `contracts/`, and public synthetic fixtures).

## 1. Entrypoint & Process Contract (`program/run`)

The rebuilt deliverable MUST expose an executable at `program/run` (with supporting binaries/libraries under `program/`) that accepts the exact CLI contract in `.spec/contracts/cli.schema.json`:

- `program/run version` -> prints `<name> <semver> (<commit>)` to stdout, exit `0`.
- `program/run serve --config <path> [--twin-mode]` -> starts HTTP API + Streamable HTTP `/mcp` (when `server.enable_mcp_http` is true) + background download worker + release watcher (disabled in `--twin-mode` unless triggered via API) + AirVPN fail-closed tunnel manager.
  - `--twin-mode`: enables localhost-only offline twin mode:
    - Uses an in-process loopback VPN transport backend when AirVPN is enabled and no live kernel/WireGuard peer exists (still respecting `airvpn.enabled`, fail-closed tunnel down state, and `wireguard_config_path` validation if supplied; if `wireguard_config_path` is empty in `--twin-mode` and `airvpn.enabled` is true, loopback tunnel connects unless `wireguard_config_path` points to an unreachable/invalid config or explicit disconnect occurs; if `wireguard_config_path` is explicitly provided with an invalid/unconfigured state or AirVPN cannot connect, BitTorrent MUST remain fail-closed `paused_vpn_down`).
    - Allows self-signed TLS certificates ONLY for `127.0.0.1` / `localhost` NNTP servers.
    - Disables external BitTorrent DHT/public trackers; uses only tracker URLs present in `.torrent` metadata.
    - Disables automatic background AirVPN live rotation loop and periodic watcher loop so deterministic API triggers control timing.
- `program/run mcp stdio --config <path> [--twin-mode]` -> serves newline-delimited JSON-RPC 2.0 MCP over stdin/stdout (`initialize`, `tools/list`, `tools/call`, `resources/list`, `resources/read`).
- Thin HTTP client subcommands (reading `YARRR_URL`, `YARRR_API_KEY`, `YARRR_BEARER_TOKEN`):
  - `health`, `discover --q <q> --type <movie|collection|series>`, `media`, `wanted [missing|cutoff] [--include-unreleased]`, `watcher [run|rss-sync]`, `adopt-torrents [--backup-dir|--torrent|--source-dir|--categories|--apply|--limit]`, `profiles`, `indexers`, `airvpn [select-best]`, `sync [jellyfin|trakt]`.
  - Exit codes: `0` on HTTP `<400` / clean shutdown, `1` on runtime or HTTP `>=400`, `2` on usage / unknown subcommand / flag parse error.

## 2. Authentication, Authorization, Idempotency & Secret Hygiene

1. **Unauthenticated endpoints**: ONLY `GET /healthz` and `GET /.well-known/oauth-protected-resource` are public. Every `/api/v1/*` and `/mcp` route requires authentication and returns `401` with `ErrorEnvelope` (`error.code = "unauthorized"`) when missing or invalid (`AUTH-01`).
2. **API Key Auth**: Constant-time comparison against `X-Api-Key` matching the secret resolved from `auth.api_key_env`. Grants scopes `yarrr:read`, `yarrr:write`, `yarrr:admin`.
3. **Pocket ID / OIDC Bearer JWT Auth (`AUTH-02`, `ADV-03`)**:
   - Discovers `jwks_uri` from `<issuer_url>/.well-known/openid-configuration` (never fetching `jku`/`x5u` from untrusted JWT headers — zero SSRF!).
   - Accepts asymmetric signatures (`RS256`, `EdDSA`) verified against issuer JWKS keys.
   - MUST reject with `401`: `alg: none`, `HS256`/`HS384`/`HS512` algorithm confusion, malformed tokens, unknown/unmatched `kid`, wrong `iss`, wrong `aud`, expired `exp`, premature `nbf`.
   - Scope enforcement: `GET` routes and read-only MCP tools require `yarrr:read`; mutations (`POST`/`PATCH`/`DELETE`) and write MCP tools require `yarrr:write`; `yarrr:admin` implies all scopes. Missing scope returns `403` (`forbidden`).
4. **RFC 9728 Metadata**: `GET /.well-known/oauth-protected-resource` returns JSON containing `resource`, `authorization_servers`, `bearer_methods_supported: ["header"]`, `scopes_supported: ["yarrr:read", "yarrr:write", "yarrr:admin"]`, `provider_kind`.
5. **Idempotency (`IDEMP-01`, `ADV-04`)**:
   - Applies to `POST`/`PUT` requests carrying `Idempotency-Key`.
   - Key length `< 8` or `> 128` -> `400` (`validation_error`).
   - Same key + same method + same path + identical body SHA-256 -> replay cached status code & body with header `X-Idempotency-Replayed: true` and zero duplicate side effects.
   - Same key + different method, path, or body SHA-256 -> `409` (`idempotency_conflict`).
6. **Zero Secret Leakage (Hard Invariant #4, `SEC-01`, `ADV-05`)**:
   - Never log, return over HTTP/MCP, or persist in SQLite any raw API keys, WireGuard private keys, Usenet passwords, OpenSubtitles passwords, Jellyfin/Trakt tokens, or indexer `apikey`/`passkey`/`token` query parameters.
   - Release search responses and stored `downloads.download_url` MUST strip secret query params (`apikey`, `passkey`, `token`, `key`, `secret`); credentials are injected strictly in-memory at fetch time.

## 3. Storage, SQLite WAL & Online Migrations

- Embedded SQLite in **WAL mode** (`PRAGMA journal_mode = WAL; PRAGMA foreign_keys = ON;`). No specific SQLite implementation is mandated (pure-Blood `pkg/bsqlite` or C FFI `libsqlite3` are both acceptable), provided every storage invariant below holds through real application entrypoints.
- Must create/migrate the exact relational schema in `.spec/contracts/schema.sql`, preserving all `CHECK` constraints, `UNIQUE` indexes, and `FOREIGN KEY` rules.
- **Storage Engine Acceptance Invariants (`STORAGE-01`..`STORAGE-04`, `.spec/conformance/vectors/storage_wal_fk_clock.json`):**
  - **`STORAGE-01` (Advancing SQL default timestamps):** Real application writes relying on SQL `DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))` (e.g., `root_folders.created_at`, `media_items.created_at`) MUST record live advancing UTC wall-clock timestamps on each statement — NEVER a frozen default clock (such as `bsqlite`'s stopped `2026-12-15T16:00:00Z` clock) or a startup-only timestamp.
  - **`STORAGE-02` (Per-connection foreign-key enforcement on fresh connections):** `PRAGMA foreign_keys = ON` MUST be enabled on EVERY newly opened connection (including after daemon restart/reopen). Real HTTP mutations referencing nonexistent foreign keys (`media_items.profile_id`, `downloads.media_item_id`, `downloads.indexer_id`) MUST fail (`400`, zero rows persisted), and `DELETE /api/v1/media/{series_id}` MUST cascade `episodes` cleanly with `0` `PRAGMA foreign_key_check` violations.
  - **`STORAGE-03` (Committed uncheckpointed WAL durability across reopen):** Committed WAL transactions residing strictly in `<db>-wal` (before checkpointing into the main DB file) MUST survive unclean `SIGKILL` termination and reopen from `(main DB + -wal)` without `-shm` with zero data loss and clean `PRAGMA integrity_check`.
  - **`STORAGE-04` (Rolled-back and rejected state absent):** Failed HTTP mutations (FK/CHECK violations) and rolled-back transactions MUST leave zero partial rows or orphan domain events both immediately and after daemon reopen.
  - **Tower isolation boundary:** Read-only Tower shadow parity (`WO-BLD-05`) uses a dedicated ephemeral SQLite database in writable temp storage and NEVER opens or shares the production SQLite database or its live `-wal`/`-shm` sidecars.
- **Seeded defaults on fresh DB**:
  - Default Media Profile `prof-hd-2gb-hr` (`HD 2GB/hr`, `is_default=1`, `auto_upgrade=0`, `primary_resolution='1080p'`, `cutoff_quality='Bluray-1080p'`, `fallback_resolutions_json='["2160p"]'`, `allow_auto_upgrade_to_fallback=0`, `movie_max_mb_per_min=33.3`, `tv_max_mb_per_min=25.0`, `prefer_usenet_over_bittorrent=1`, `min_seeders=1`, `metadata_stuck_timeout_sec=3600`, `no_progress_stall_timeout_sec=86400`, `reject_poison_files=1`, `subtitle_languages_json='["en"]'`, `extensions_json='{"codec_scores":{},"hdr_scores":{},"audio_scores":{}}'`).
  - Default Indexers: `idx-nzbgeek` (enabled), `idx-tpb` (enabled), `idx-yts` (enabled), `idx-limetorrents` (**disabled**, `enabled=0`).
- **Lossless online migration (`MIGRATE-V021`)**: Opening `.spec/conformance/fixtures/legacy_v021.sqlite.sql` MUST succeed online in WAL mode without data loss, preserving existing `media_items` (defaulting `minimum_availability='released'`) and `blocklist` rows while upgrading `downloads` with ADV-23 columns (`heartbeat_at`, `worker_lease_id`, `recovery_attempts`, `next_retry_at`) and upgrading `blocklist.reason` `CHECK` constraint to accept `nntp_missing_article` and `unpack_failed`.

## 4. Full HTTP API & MCP Surface

All 29 paths / 36 operations in `.spec/contracts/openapi.json` MUST match their OpenAPI schemas and HTTP status codes:
- `GET /healthz`: returns `HealthStatus` including `status` (`ok` or `degraded` when AirVPN enabled & `!bittorrent_allowed`), `version`, `commit`, `sqlite_wal`, `airvpn`, `usenet`, and `recovery` (`worker_id`, `active_leases`, `stale_reconciled`, `ghost_blocklists_reconciled`, `usenet_no_progress_retries`, `bt_stall_blocklists`, `escalated_terminal`).
- `GET /api/v1/discover/search?q=&type=movie|collection|series` -> `200 {"results": [...]}` or `400 validation_error`.
- `GET/POST /api/v1/root-folders` -> list `{"root_folders": [...]}` or create `201` (default `recycle_path = <path>/.recycle`, `recycle_retention_days = 30`).
- `POST /api/v1/library/adopt` (`{"root_folder_id": "..."}`) -> in-place adoption with **zero renames/moves** (`ADOPT-01`), ignoring trailers/extras/featurettes/samples (`ADV-06`), preserving existing non-empty `episode_id` links and auto-linking `SxxExx` / dotted `Sxx.Eyy` (`ADV-15`, `ADV-19`).
- `POST /api/v1/library/rename` (`{"media_item_ids": [...], "dry_run": true|false, "preview_token": "..."}`) -> `dry_run` defaults to `true` returning `RenamePlan` with `preview_token` and zero disk writes (`RENAME-01`); `dry_run: false` without matching `preview_token` returns `428` (`preview_required`); with valid token applies renames cleanly inside root bounds.
- `GET/POST /api/v1/media`, `GET/PATCH/DELETE /api/v1/media/{id}`, `POST /api/v1/media/{id}/search`, `POST /api/v1/collections` (flat movie folders, never nested under collection subfolder).
  - Movies: TMDB metadata (`in_cinemas_date`, `digital_release_date`, `physical_release_date`, `minimum_availability` default `released`, computed `availability_status`: `announced`/`in_cinemas`/`released`, `library_status`: `unreleased`/`missing`/`available`).
  - TV Series: TVDB v4 (handling both flat and nested `data.series` shapes, `ADV-10`), Season 0 Specials default `monitored=false`, English aliases persisted in `metadata_json.aliases` (`ADV-18`), `original_language` persisted for `ADV-21`.
- `GET /api/v1/wanted/missing` (`?include_unreleased=true`) & `GET /api/v1/wanted/cutoff`.
- `POST /api/v1/watcher/run` (`{"refresh_metadata": true}`) -> skips unreleased titles, searches eligible released missing movies (respecting cooldown & `max_searches_per_pass`) and aired TV episodes within `recent_episode_window_days` (default 14 days, `ADV-10`).
- `POST /api/v1/watcher/rss-sync` -> query-less RSS pull from enabled indexers, matches in memory against monitored missing movies/episodes, enqueues matches (`PIPE-RSS-SYNC-01`).
- `GET/POST /api/v1/profiles`, `GET/POST /api/v1/indexers`, `POST /api/v1/releases/search`.
- `GET/POST /api/v1/downloads`, `DELETE /api/v1/downloads/{id}`:
  - `POST /api/v1/downloads` returns `202`; blocks with `409` (`upgrade_not_approved`) when a media file already exists, profile `auto_upgrade=false`, and `approve_upgrade != true`.
- `POST /api/v1/torrents/adopt` & `POST /api/v1/torrents/adopt-batch`: dry-run default (`dry_run: true`), compacts non-media companions into `.partfile`, enforces 100% SHA-1 piece verification (`409 sha1_verification_failed` on any mismatch, rolling back temp `.partfile`, never deleting foreign source files, `ADV-11`), persists metainfo/file maps across daemon restarts (`PIPE-ADOPT-SEED-01`).
- `GET /api/v1/airvpn/status`, `POST /api/v1/airvpn/select-best-server` (selects lowest-load healthy server & forwarded port, emits `airvpn.server_selected`).
- `POST /api/v1/subtitles/search` (OpenSubtitles REST v1 only; MUST send `Accept: application/json` on `/login`, `/subtitles`, `/download`, and honor `/login` `base_url` when HTTPS host returned, `ADV-13`).
- `GET /api/v1/recycle`, `POST /api/v1/recycle/{id}/restore` (returns `409 restore_collision` if `original_path` is occupied without touching active file, `ADV-02`; `400 restore_out_of_bounds` if escaping root; restores video + companions together when path is vacant).
- `POST /api/v1/sync/jellyfin` & `POST /api/v1/sync/trakt` (idempotent catalog sync & Jellyfin refresh).
- `GET /api/v1/events`: Server-Sent Events (`Content-Type: text/event-stream`), immediately emits `: connected\n\n` and streams persisted `DomainEvent` frames as `id: <seq>\nevent: <event_type>\ndata: <json>\n\n`.
- **MCP**: `/mcp` (Streamable HTTP) and `mcp stdio` expose the exact 13 tools and 4 resources in `.spec/contracts/mcp.schema.json`. `yarrr_releases_search_and_grab` MUST enforce the exact same upgrade gate (`upgrade_not_approved` error when file exists and `approve_upgrade` is false, `ADV-08`).

## 5. Naming, NFO, Profile Ranking & Original-Language Policy

- **Jellyfin Naming (`NAME-01`, `NAME-02`, `NAME-03`)**:
  - Movies: `<Sanitized Title> (<Year>) [tmdbid-<id>]/<Sanitized Title> (<Year>).<ext>` (flat under movies root).
  - TV: `<Sanitized Show> (<Year>) [tvdbid-<id>]/Season <NN>/<Sanitized Show> - S<NN>E<NN> - <Sanitized Episode Title>.<ext>`.
  - Sanitization replaces/strips `:`, `/`, `\`, `..`, `?`, `*`, `<`, `>`, `|`, `"` (specifically `:` -> ` - ` so `Dune: Part Two` -> `Dune - Part Two`), never escaping root.
- **Jellyfin NFO XML**: Atomic write (`.tmp` + rename) with UTF-8 XML header: `<movie>` (`<title>`, `<year>`, `<plot>`, `<runtime>`, optional `<set><name>...</name></set>`, `<uniqueid type="tmdb" default="true">`), `<tvshow>` (`<uniqueid type="tvdb" default="true">`), `<episodedetails>` (`<title>`, `<season>`, `<episode>`, `<aired>`, `<uniqueid>`).
- **Profile Ranking (`PROF-01..05`, `ADV-07`, `ADV-12`, `ADV-18`, `ADV-19`, `ADV-20`, `ADV-21`)**:
  - Usenet preferred over BitTorrent whenever both satisfy profile.
  - Size caps: `movie_max_mb_per_min` (`33.3` MB/min default) and `tv_max_mb_per_min` (`25.0` MB/min default).
  - Fallback resolution (e.g., `2160p`) ONLY when zero valid primary (`1080p`) candidates exist; never auto-upgrade primary -> fallback when `allow_auto_upgrade_to_fallback=false`.
  - Reject 0/unknown seeders, poison extensions, fake double extensions, password-protected releases.
  - Exact title boundary matching (normalize apostrophes; match official TVDB English aliases; reject prefix spin-offs/sequels like `Dune Part Two` for `Dune` or `Harry Potter Wizards of Baking` for `Harry Potter`).
  - Dotted episode tokens (`S03.E01`) supported alongside `S03E01`.
  - Original-language audio policy (`RULING-09`, `ADV-21`): English-original titles reject foreign-only dubs (`Castellano`, `Espanol`, `German`, `French`, `VOSTFR`, `Italian`, `Russian`, `Latam`, etc.) unless `Multi`/`Dual`/`English` is present; non-English-original titles accept their native language while rejecting third-party dubs.
  - `extensions.prefer_smallest=true` (`ADV-20`): ranks Usenet > BitTorrent first, then smallest valid `size_bytes` (`>= 40 MB`) across primary and fallback resolutions.

## 6. Dual Download Engines, Safe Unpack & Failover

- **Usenet**:
  - Direct TLS NNTP over host network by default (`route_usenet_via_vpn=false`, `VPN-02`); fail-closed via AirVPN dialer when `route_usenet_via_vpn=true`.
  - Global connection semaphore strictly bounded by `Server.MaxConnections` across concurrent NZB jobs (`ADV-14`).
  - yEnc decoding validates both `pcrc32` (per-segment) and `crc32` (whole-file) on multi-part `=yend` (`ADV-14`).
  - Obfuscated multi-file NZBs sharing identical yEnc `name=` write to isolated temp paths and derive final filenames from quoted `<file subject>` (deduplicating collisions) (`ADV-16`).
  - Safe extraction (ZIP, RAR4, RAR5): pre-flight checks reject `../`, absolute paths, Windows backslash traversal `..\\..\\` (`ADV-01`), symlinks, password-protected entries (distinguishing real RAR5 encryption headers from arbitrary `0x04` payload bytes, `ADV-09`), poison files, and size limits before writing to library.
  - Corrupt Usenet failures (yEnc CRC mismatch, missing `=ybegin`, corrupt NZB XML, HTTP 404/410 NZB) MUST be blocklisted as `par2_unrepairable` and trigger automatic failover; NNTP 430 -> `nntp_missing_article` + failover; encrypted archive -> `password_protected` + failover; transient NNTP/network errors (`502`, socket timeout) MUST NOT be blocklisted (`ADV-17`).
- **BitTorrent + AirVPN**:
  - Fail-closed kill-switch: when `airvpn.enabled=true` and tunnel is down, zero BitTorrent traffic (peer, tracker, DHT, PEX, LSD, torrent DNS) may traverse the host interface (`VPN-01`), active BT jobs pause as `paused_vpn_down` (`recovery_attempts=0`).
  - Zero-duplication move-and-seed: move completed video file directly into final Jellyfin path with zero copy left in staging; compact boundary/companion non-media spans into `.partfile`; keep seeding from relocated file + `.partfile`; persist across restarts (`PIPE-BT-01`, `PIPE-ADOPT-SEED-01`).
  - Verified upgrades move old video + companion subtitles together into per-root `.recycle/` (`30`-day default expiry) only AFTER replacement is verified (`UPG-01`, `UPG-02`).

## 7. Crash Recovery, Durable Leases & Bounded Stall Watchdog (`ADV-22`, `ADV-23`)

1. **Startup Crash Recovery (`ADV-22`)**: Requeue orphaned mid-flight downloads (`fetching_metadata`, `downloading`, `verifying`, `unpacking`, `importing`) to `queued` (resetting `progress_pct=0`, clearing stale errors/leases), while preserving `seeding`, `completed`, `failed`, `blocklisted`, and `paused_vpn_down`.
2. **Atomic Blocklist Transition (`ADV-23`)**: Marking a download `blocklisted` MUST atomically update `downloads.status`, insert into `blocklist`, and emit `download.blocklisted_fallthrough` in a single SQLite transaction.
3. **Ghost Blocklist Reconciliation (`ADV-23`)**: Startup and periodic reconciliation heal any pre-existing active row whose `(protocol, release_id)` is already in `blocklist` to `status='blocklisted'` preserving `error_code = blocklist.reason`, incrementing `/healthz` `recovery.ghost_blocklists_reconciled`.
4. **Durable Leases, Heartbeats & Bounded Escalation (`ADV-23`)**:
   - Active workers claim jobs atomically with `worker_lease_id` and periodically flush `heartbeat_at`, `bytes_done`, `last_progress_at`.
   - Monotonic elapsed watchdog distinguishes slow-but-progressing downloads (NEVER restarted, `recovery_attempts=0`) and `paused_vpn_down` (NEVER charged a recovery attempt) from wedged NNTP sockets (bounded socket read deadline + no-progress watchdog -> requeue with `recovery_attempts += 1` and exponential backoff `next_retry_at`, incrementing `usenet_no_progress_retries`) and stalled no-peer BitTorrent jobs (blocklisted as `no_progress_stall` past timeout, completing cleanly if peers return before timeout).
   - Once `recovery_attempts >= max_recovery_attempts` (default `3`), escalate to terminal `status='failed'`, `error_code='recovery_budget_exhausted'`, incrementing `/healthz` `recovery.escalated_terminal` (zero infinite retry storms).

## 8. Performance Budgets (`.spec/benchmarks/thresholds.json`)

- Read API p95 latency `<= 50 ms` against local SQLite WAL.
- Idle RSS `<= 150 MB`; active load soft cap `<= 1024 MB`.
- Zero leaked file descriptors or background worker tasks across sustained runs.

## 9. v2 Contract Clarifications (`v2_cli_envelopes_hydration_lease`)

These clarifications remove clean-room ambiguity observed during the first v1 evaluation without altering any v1 behavior:

1. **Dual CLI Flag Syntax (`CLI-FLAG-01`, `.spec/contracts/cli.schema.json` v2):**
   - Every value-taking flag (`--config`, `--q`, `--type`, `--backup-dir`, `--torrent`, `--source-dir`, `--categories`, `--limit`) MUST accept BOTH `--flag=value` (e.g. `serve --config=/path/to/config.json --twin-mode`, `discover --q=dune --type=movie`) AND `--flag value` (e.g. `serve --config /path/to/config.json --twin-mode`).
   - Unknown subcommands, invalid `mcp` subcommands, and malformed client flags (`discover`, `adopt-torrents`) exit `2`; `version` exits `0`.
2. **Machine-Readable External Response Envelopes (`ENVELOPE-01`, `.spec/contracts/openapi.json` v2):**
   - `GET /api/v1/media/{id}` returns `MediaItemDetail`: `{"item": <MediaItem>, "files": [...] | null, "episodes": [...] | null}`.
   - `POST /api/v1/library/adopt` returns `AdoptionSummary`: `{"root_folder_id": "...", "adopted_items": <int>, "adopted_files": <int>, "files_renamed": 0}`.
   - `GET /api/v1/airvpn/status` returns `AirVPNStatus`: `{"enabled": <bool>, "state": "...", "bittorrent_allowed": <bool>, "auto_heal_enabled": <bool>, "auto_heal_rotations": <int>, ...}`.
   - `POST /api/v1/airvpn/select-best-server` returns `{"best_server": <AirVPNServerInfo>, "forwarded_port": <int>}`.
   - All other collection/action endpoints conform to their explicit v2 OpenAPI component schemas (`RootFolderListResponse`, `MediaListResponse`, `ProfileListResponse`, `IndexerListResponse`, `DownloadListResponse`, `RecycleListResponse`, `AddCollectionResponse`, `JellyfinSyncSummary`, `TraktSyncSummary`).
3. **ID-Only Metadata Hydration & Error Boundaries (`HYDRATE-01..03`):**
   - `POST /api/v1/media` with `media_type="movie"`, `tmdb_id`, and valid `root_folder_id` (and NO `title` field) MUST fetch metadata from the configured TMDB provider, populate `title`, `year`, `runtime_minutes`, release dates, `availability_status`, `library_status`, and Jellyfin flat `folder_path`, and return `201` (`MediaItem`). Repeating an already-tracked `tmdb_id` returns the existing item without duplicating rows.
   - `POST /api/v1/media` with `media_type="series"`, `tvdb_id`, and valid `root_folder_id` (and NO `title` field) MUST fetch series metadata and episodes from the configured TVDB provider, create episodes with Season 0 Specials `monitored=false` and regular seasons inheriting `monitored`, and return `201` (`MediaItem`), with episodes returned by `GET /api/v1/media/{id}`.
   - Boundary errors — new `tmdb_id` with nonexistent `root_folder_id`, unknown/404 upstream `tmdb_id` or `tvdb_id`, or unsupported `media_type` — MUST return `400` (`ErrorEnvelope`) and persist zero new rows.
4. **Live Active Worker Lease, Heartbeat & `/healthz` Semantics (`LEASE-01`):**
   - While a background download is actively running (`fetching_metadata` or `downloading`), the worker MUST persist a non-empty `worker_lease_id` matching `/healthz` `recovery.worker_id` and a valid UTC `heartbeat_at` timestamp on the `downloads` row (observable via both `GET /api/v1/downloads` and SQLite), and `GET /healthz` MUST report `recovery.active_leases >= 1`.
   - Once the download completes, transitions to `seeding`/`paused_vpn_down`/`failed`/`blocklisted`, or is removed, the active lease MUST be released (`worker_lease_id` cleared and `/healthz` `recovery.active_leases` decremented back to `0`).

## v3 Read-Only Adoption Parity Clarifications (`ADOPT-V3-01..04`)
1. **Unhydrated Disk-Only TV Adoption (`ADOPT-V3-01`):**
   - When `POST /api/v1/library/adopt` scans a `series` root folder containing TV series folders that have **not** been previously hydrated via a metadata provider, the application MUST create the series `media_items` row(s) and `media_files` row(s), MUST link `episode_id` ONLY to preexisting hydrated `episodes` rows, and MUST **NOT** invent/synthesize `episodes` rows from filenames (`GET /api/v1/media/{id}` returns `episodes: []` and adopted `media_files` carry empty/unset `episode_id`).
   - Trailers, samples, `Extras` directories, hidden dirs, `.recycle`, and zero-byte files MUST be excluded; `files_renamed` MUST equal `0`.
2. **Pre-Hydrated TV Episode Linkage Preserved (`ADOPT-V3-02`):**
   - When a TV series HAS been pre-hydrated from TVDB prior to adoption, `POST /api/v1/library/adopt` MUST preserve and link BOTH `SxxExx` and dotted `Sxx.Eyy` video files to the exact preexisting hydrated episode IDs without inventing extra episodes or renaming files.
3. **Repeat Adoption Counter & Idempotency Semantics (`ADOPT-V3-03`):**
   - On repeat `POST /api/v1/library/adopt` calls over an already-adopted movie or series root folder:
     - `adopted_items` counts ONLY newly created `media_items` (`0` when no new folders were added; `+N` if `N` new folders were added).
     - `adopted_files` reports the **total** number of matched non-decoy video files scanned and upserted in that root folder on **every** call (NOT newly inserted files only).
     - Persisted `media_items` and `media_files` MUST remain strictly idempotent (zero duplicate rows), `files_renamed == 0`, and zero decoys adopted.
4. **Metadata-Only Adoption Over Stat-Able Unreadable Media Files & Boundary Errors (`ADOPT-V3-04`):**
   - Adoption MUST rely solely on filesystem directory/stat metadata and MUST succeed cleanly on stat-able directories containing `chmod 0000` (content-unreadable, `EACCES` on `open()`) media files without reading media file bytes, renaming, or mutating the tree.
   - Calling `POST /api/v1/library/adopt` with an unknown `root_folder_id` MUST fail with HTTP `400` or `404` `ErrorEnvelope` and leave zero persisted rows or filesystem changes.
