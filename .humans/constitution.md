# Yarrr Constitution

## Hard Invariants (Never Violate)
1. **AirVPN Fail-Closed Kill-Switch:** When AirVPN is enabled for BitTorrent, zero BitTorrent traffic (peer connections, tracker announces, DHT, PEX, LSD, or DNS lookups for torrent peers/trackers) may ever traverse the host network interface. If the AirVPN tunnel is down or misconfigured, BitTorrent traffic must halt immediately—never silently fall back to the host network. Usenet uses direct TLS over the host network by default (`route_usenet_via_vpn` optional, off by default).
2. **Non-Destructive Library & In-Place Adoption:** Never auto-rename existing adopted media files—renaming is strictly an explicit opt-in API/CLI action with mandatory dry-run preview support. Never delete or overwrite an existing managed media file until a verified replacement is in place; replaced files and their companion subtitles must move together to the per-root recycle folder (never immediate hard-delete). File operations and archive extraction must never escape configured root folders.
3. **Zero-Duplication Move-and-Seed Integrity:** Moving completed BitTorrent media files into the library must not duplicate video files on disk and must never corrupt or invalidate ongoing seeding data.
4. **Zero Secret Leakage:** Never log, expose in errors, persist in plain diagnostic dumps, or emit in fixtures any credentials—including AirVPN WireGuard private keys, AirVPN API keys, Usenet credentials, indexer keys, TMDB/TVDB/OpenSubtitles keys, Jellyfin tokens, Trakt OAuth tokens, or Pocket ID OAuth client secrets.
5. **No Unrequested Network Egress or Telemetry:** Yarrr never phones home, sends telemetry, or contacts external services not explicitly configured by the user.
6. **Separation of Duties:** Implementation workers never modify `.humans/` or `.spec/`, and never weaken specs, conformance vectors, or gates to make code pass.

## Ordered Tie-Breakers (Autonomous Spec Resolution)
When `.spec/` has an ambiguity or gap that does not violate a Hard Invariant, the Spec Maintainer resolves it in this strict order:
1. **Privacy & Leak Prevention** (VPN isolation, secret protection, poison-file rejection, safe extraction)
2. **Data & Library Integrity** (in-place safety, atomic placement, zero-duplication seeding, recycle before delete)
3. **Correctness & Determinism** (predictable matching, profile scoring, Usenet-over-BitTorrent priority, idempotent sync)
4. **API & Storage Compatibility** (non-breaking API/MCP evolution, lossless SQLite migrations)
5. **Reliability & Resource Bounds** (dead/stalled torrent fallthrough, bounded memory/disk/goroutines, graceful recovery)
6. **Throughput & Latency** (50-conn NNTP saturation, fast unpack, responsive API/MCP)
7. **Simplicity & Agent Ergonomics** (clean, self-describing HTTP/JSON, MCP, and CLI)

## Escalation Budget & Human-Only Decisions
- **Escalation Budget:** ≤ 2 Human Decision Cards per week (3-option plain-prose cards in `.work/escalations/`).
- **Always Escalate (Never Auto-Ship):**
  - Any Hard Invariant conflict or change to AirVPN kill-switch behavior.
  - Breaking changes to public HTTP/MCP/CLI contracts or library naming defaults.
  - Destructive SQLite migrations, storage engine changes, or auth model changes.
  - Enabling disabled-by-default indexers (e.g., LimeTorrents) or adding mandatory paid/cloud dependencies.
  - Licensing changes or changes outside Standing PRD numeric envelopes.
