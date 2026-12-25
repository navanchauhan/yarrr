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

- **RULING-05 (Release Watcher, Availability Windows & Automatic Failover):** Tracking announced/upcoming movies and airing TV episodes without exhausting indexer quotas or stranding dead releases.
  - Decision: Track TMDB theatrical/digital/physical release dates (`minimum_availability` defaults to `released`) and TVDB episode air dates (Season 0 Specials default unmonitored); run a background watcher every 15 min that skips unreleased titles, auto-searches recently-aired TV episodes (14-day window) and released missing movies (6h cooldown, capped per pass), and automatically fails over across ranked candidates on NNTP 430, encrypted/corrupt RAR4/RAR5, poison, or stalled downloads.
  - Revisit trigger: Owner requests RSS-feed ingestion, custom per-show air windows, or different default `minimum_availability`.

- **RULING-06 (Foreign Torrent Adoption & Persistent Zero-Duplication Seeding):** Migrating existing BitTorrent seeds (e.g., from qBittorrent) into Yarrr without duplicating library video files or risking unverified deletions.
  - Decision: Support dry-run-first single and batch foreign `.torrent`/`.fastresume` adoption that maps video files to existing library copies, compacts only non-media companions into `.partfile`s, enforces 100% cryptographic SHA-1 piece verification before seeding over fail-closed AirVPN, persists metainfo/spans across restarts, and never auto-deletes foreign source files.
  - Revisit trigger: Owner explicitly authorizes an automated post-verification source-cleanup mode.

- **RULING-07 (Language-Agnostic 100% Reproducibility Boundary):** Ensuring Yarrr can be cleanly reimplemented in another language/runtime (e.g., Python, Bun/Node, Rust) using only `.humans/` and `.spec/`.
  - Decision: Keep twins, black-box conformance, adversarial holdouts, golden DB migration fixtures, and resource benchmarks 100% decoupled from application source (zero `internal/` imports, pluggable `--sut-cmd`), with complete HTTP/MCP/CLI wire schemas and live-calibrated twin responses.
  - Revisit trigger: Only if a future protocol requires an in-process native hook that cannot be expressed over OS/network boundaries.

- **RULING-08 (True RSS Sync & AirVPN Auto-Heal):** Scaling release monitoring across large libraries at constant indexer API cost and maintaining resilient AirVPN connectivity.
  - Decision: Run True RSS Sync every 15 min (1 feed pull per enabled indexer, matched locally in memory against all monitored missing movies, aired episodes, and opt-in upgrades) alongside bounded targeted searches; run a periodic fail-closed AirVPN tunnel health monitor that auto-rotates via `SelectBestServer` on sustained tunnel degradation.
  - Revisit trigger: Owner disables RSS sync or adds push-based indexer webhooks.

- **RULING-09 (Original-Audio & English-Subtitle Policy):** Preventing unwanted foreign dubs while preserving authentic native audio on international titles.
  - Decision: Default to English audio (rejecting foreign-only dubs unless Multi/Dual/English is present); when a title's TMDB/TVDB `original_language` is non-English, allow releases in that native language (still rejecting third-party dubs) and fetch English subtitles via OpenSubtitles.
  - Revisit trigger: Owner requests per-profile multi-language dub or subtitle overrides.
