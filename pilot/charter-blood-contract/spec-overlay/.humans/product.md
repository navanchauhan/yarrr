# Yarrr Product Intent (Language-Neutral Rebuild Contract)

## Vision & Users
Yarrr is a single, self-hosted native service built **agent- and API-first** that replaces **Sonarr, Radarr, qBittorrent, Usenet client (SABnzbd/NZBGet), Bazarr, and Prowlarr** in one cohesive binary. Primary operators are AI agents (via MCP & HTTP API), automation scripts, and a single self-hosting owner managing a personal Jellyfin library.

## Delivery Surface & Runtime
- **Binary & Storage:** Single self-contained native binary (`program/run`) with embedded **SQLite (WAL mode)**.
- **Interfaces (v1):** Versioned HTTP/JSON API, native **MCP server** (Streamable HTTP `/mcp` and `mcp stdio`), and thin CLI wrapper. No web UI in v1.
- **Auth:** API-key auth plus **OAuth/OIDC (Pocket ID compatible)** for HTTP/JSON API and MCP access.
- **Media Scope (v1):** TV Shows (series, seasons, episodes) and Movies (including Movie Collections as metadata). Keep domain seams extensible for Books and Music in future initiatives.

## Core Outcomes (v1)
1. **Metadata, Discovery & Release Watching (`TMDB` + `TVDB`):** Search and add TV shows (TVDB primary, Season 0 Specials default unmonitored), movies (with TMDB theatrical/digital/physical release dates and `minimum_availability` defaulting to `released`), and movie collections (flat folders); write Jellyfin-compatible `.nfo` files on new imports; run a quota-bounded background Release Watcher and True RSS Sync for `wanted/missing` and opt-in `wanted/cutoff` upgrades.
2. **Built-In Indexers & Media Profiles:** Support Torznab, Newznab (e.g., NZBgeek), RSS, plus **native definitions for The Pirate Bay and YTS**. **LimeTorrents ships disabled by default.**
   - Default seeded profile **`HD 2GB/hr`**: `1080p` primary, `Bluray-1080p` cutoff, size caps `33.3 MB/min` (movies) / `25 MB/min` (TV), `4K` fallback only when no `1080p` exists, no auto-upgrade to 4K, **automatic upgrades off by default** (first file stays unless profile opts in or user approves).
   - **Usenet preferred over BitTorrent** whenever both satisfy the profile.
   - **First-class dead/poison torrent rules:** reject 0/unknown seeders; metadata-stuck (~1h) and no-progress stall (~24h) -> blocklist release and fall through to next candidate; reject poison files (executables, password-protected archives, fake/double extensions) on sight.
   - Leave codec/HDR/audio scoring as unpopulated extension points in v1 (supporting `prefer_smallest` extension).
3. **Native Dual Download Engines:**
   - **Usenet:** Direct TLS (`:563`, high concurrency e.g. 50 connections), NZB parsing, yEnc decoding, PAR2 check/repair, safe ZIP & single/multi-volume RAR4/RAR5 extraction, and automatic candidate failover on NNTP 430 / encrypted / poison / corrupt releases. Optional `route_usenet_via_vpn` setting (off by default).
   - **BitTorrent + Native AirVPN:** In-process fail-closed WireGuard tunnel, forwarded-port support, **AirVPN API key** integration for automatic best-server & forwarded-port discovery with auto-heal, and restart-persistent seeding.
4. **In-Place Adoption, Foreign Torrent Adoption, Zero-Duplication Seeding, & Organization:**
   - Adopt existing Jellyfin libraries in place without ever auto-renaming existing files (renaming is opt-in API/CLI with mandatory dry-run preview).
   - Adopt foreign `.torrent` / qBittorrent `BT_backup` seeds (dry-run default) directly against existing library files with `.partfile` companion compaction and mandatory 100% SHA-1 piece verification before seeding over AirVPN (never deleting foreign source files).
   - Move completed media files directly to final Jellyfin paths (`Movie Title (Year) [tmdbid-123]/Movie Title (Year).ext`, flat movie folders; `Show Title (Year) [tvdbid-456]/Season 01/Show - S01E01 - Episode Title.ext`) and keep seeding BitTorrent as a good citizen directly from the moved files with **zero video duplication**.
   - Upgrades (opt-in/manual only) verify the replacement first, then move the old media file + companion subtitles together to a per-root recycle folder (default 30-day auto-prune), and fetch fresh subtitles.
5. **Subtitles (`OpenSubtitles`) & Sync (`Jellyfin` + `Trakt`):**
   - Automatically fetch subtitles via OpenSubtitles only in v1 (REST v1 `Accept: application/json` + `/login` `base_url`).
   - Sync state with Jellyfin and trigger targeted library scans on add/upgrade/subtitle updates; authenticate and sync Trakt watchlists, custom lists, and watch state.

## Explicit Non-Goals (v1)
- Books/music implementation, graphical web UI, media transcoding/playback, codec/HDR/audio scoring defaults, Subdl or non-OpenSubtitles subtitle providers, enabling LimeTorrents by default, multi-user RBAC.
