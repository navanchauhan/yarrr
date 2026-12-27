# Initiative 001: Unified Media Stack (v1, Language-Neutral Rebuild)

## Goal
Deliver v1 of **Yarrr**: a single native, agent/API-first daemon + MCP server + CLI unifying TV/movie library management, indexer search, native Usenet & AirVPN-bound BitTorrent downloads, TMDB+TVDB metadata & NFOs, OpenSubtitles automation, `HD 2GB/hr` media profiles, zero-duplication move-and-seed organization, Jellyfin sync, and Trakt sync.

## Capabilities in Scope
1. **API-First Core, MCP & Auth:** Versioned HTTP/JSON API, native MCP server, thin CLI, API-key + Pocket ID compatible OAuth/OIDC, structured errors, idempotent mutations, and SSE event stream.
2. **Catalog, Metadata & NFOs (`TMDB` + `TVDB`):** Search/add TV shows (TVDB primary), movies, and movie collections (TMDB primary, flat movie folders); auto-fetch metadata/artwork and write Jellyfin-compatible `.nfo` files for new imports.
3. **Indexers & Media Profiles:** Torznab, Newznab (NZBgeek), RSS, plus native The Pirate Bay & YTS indexers (LimeTorrents disabled by default). Default `HD 2GB/hr` profile (1080p primary, Bluray-1080p cutoff, 33.3 MB/min movies / 25 MB/min TV, 4K fallback only, no auto-upgrade by default), Usenet preferred over BitTorrent, dead/poison torrent rejection & 1h/24h stall blocklist fallthrough, codec/HDR/audio as empty extension points.
4. **Native Downloaders:**
   - Usenet: direct TLS (`:563`, 50+ connections), NZB/yEnc/PAR2/safe unpack, optional `route_usenet_via_vpn` (off by default).
   - BitTorrent + AirVPN: fail-closed in-process WireGuard tunnel, forwarded-port support, AirVPN API auto-best-server/port discovery, and zero-duplication move-and-seed storage mapping.
5. **In-Place Organizer, Recycle & Subtitles:** Adopt existing libraries untouched; opt-in rename with mandatory dry-run; Jellyfin ID naming for new imports; verified upgrade replacement moving old video + companion subtitles to per-root 30-day recycle folder; OpenSubtitles-only subtitle automation.
6. **Jellyfin & Trakt Sync:** Real-time Jellyfin library state sync & targeted scan triggers; Trakt OAuth and bidirectional list/watchlist/watch-state sync.

## Out of Scope
- Books/music implementations, web UI, transcoding/playback, codec/HDR/audio default scoring, Subdl, LimeTorrents enabled by default, multi-user RBAC.
