<p align="center">
  <img src="assets/logo.svg" alt="Yarrr" width="600">
</p>

Yarrr is a self-hosted, single-binary Go media stack that replaces Sonarr, Radarr, qBittorrent, NZBGet, Bazarr, and Prowlarr. It manages TV shows, movies, and collections in SQLite, downloads over direct TLS Usenet or BitTorrent through fail-closed in-process WireGuard (AirVPN) with zero-duplication seeding, fetches metadata and subtitles, and syncs with Jellyfin and Trakt.

It has no web UI; everything runs through the HTTP API, CLI, and MCP (with Pocket ID OAuth). Product intent lives in [`.humans/`](.humans/) and the executable contracts, formal models, and local twins live in [`.spec/`](.spec/).
