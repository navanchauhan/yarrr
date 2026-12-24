# Irreversible Human Rulings

Append-only log. Exactly 3 lines per ruling (`Context`, `Decision`, `Revisit trigger`).

- **RULING-01 (Language & Unified Stack Scope):** Consolidating Sonarr, Radarr, qBittorrent, Usenet client, Bazarr, and Prowlarr into one agent/API-first Go service.
  - Decision: Build Yarrr in Go covering TV shows, movies, movie collections, indexers, native Usenet, native BitTorrent with AirVPN, metadata, subtitles, Jellyfin sync, and Trakt sync.
  - Revisit trigger: Only if a core protocol dependency proves infeasible in Go or requires splitting into separate services.

- **RULING-02 (Storage, Auth & Surface):** Choosing default state storage, authentication, and v1 operator surface.
  - Decision: Embedded SQLite (WAL mode); HTTP/JSON API + MCP server + CLI only (no web UI in v1); API-key auth plus OAuth/OIDC compatible with Pocket ID.
  - Revisit trigger: Multi-host HA clustering, multi-user RBAC, or a future web UI initiative.

- **RULING-03 (v1 External Providers & Indexer Parity):** Ensuring immediate parity with the owner's live media stack.
  - Decision: Ship TMDB + TVDB metadata, OpenSubtitles-only subtitles, Jellyfin + Trakt sync, AirVPN WireGuard + API auto-server/port discovery, and Torznab/Newznab (NZBgeek)/RSS plus native The Pirate Bay and YTS indexers (LimeTorrents disabled by default).
  - Revisit trigger: Upstream provider shutdown or explicit initiative to add books/music or additional providers.

- **RULING-04 (Zero-Duplication Move-and-Seed, In-Place Safety & Profile Baseline):** Protecting existing Jellyfin libraries, avoiding duplicate storage, and codifying queue reliability.
  - Decision: Adopt existing libraries without auto-renaming (opt-in rename with dry-run); move completed torrent files into final Jellyfin paths with NFO support and keep seeding without duplicating video files; upgrades off by default with verified per-root 30-day recycle bin; seed `HD 2GB/hr` profile preferring Usenet over BitTorrent with dead/poison torrent rejection.
  - Revisit trigger: Explicit owner ruling to change default profile caps, recycle retention, or naming templates.
