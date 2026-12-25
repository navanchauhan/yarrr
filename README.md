<p align="center">
  <img src="assets/logo.svg" alt="Yarrr" width="520">
</p>

An agent- and API-first, single-binary Go media stack that replaces **Sonarr, Radarr, qBittorrent, NZBGet, Bazarr, and Prowlarr** in one process — built and operated under the Work-Order Architecture (`.humans/` + `.spec/`).

- **Unified acquisition:** Native TLS Usenet (multi-part yEnc, pure-Go RAR4/RAR5 unpack, auto-failover) and native BitTorrent over fail-closed in-process WireGuard (AirVPN) with zero-duplication move-and-seed and foreign torrent adoption.
- **Library & automation:** TV shows, movies, and collections via TMDB + TVDB (with True RSS Sync, release date watching, original-audio + English-subtitle policy, NFOs, and non-destructive in-place adoption with a 30-day recycle bin).
- **Ecosystem & agent surfaces:** Jellyfin + Trakt sync, OpenSubtitles, embedded SQLite (WAL), HTTP/JSON API, CLI, and MCP with Pocket ID OAuth/OIDC.
