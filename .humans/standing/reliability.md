# Standing Mandate: Reliability

## Objective
Ensure Yarrr recovers cleanly from crashes, network drops, VPN reconnects, rate limits, and partial downloads without corrupting the database, download queue, or media library.

## Auto-Ship Envelope (0 Human Interruption)
- Retry, backoff, circuit-breaker, queue checkpointing, and idempotency fixes for NNTP, BitTorrent, indexers, metadata, subtitles, Jellyfin, and Trakt integrations.
- Crash-recovery and orphan-cleanup improvements that preserve ≥ 99.9% idempotent import success across fault-injection tests.
- Zero unrecoverable partial imports or silent media loss during simulated kill/restart and VPN drop tests.
- Passes fault-injection probes, conformance suite against local twins, and private holdouts.

## Escalation Boundaries (Emit 3-Option Decision Card)
- Changes requiring manual operator intervention or offline database migration/rebuild.
- Altering retention/seeding defaults in a way that could auto-delete user media or breach private tracker hit-and-run rules.
- External API deprecations (e.g., Trakt, TMDB, Jellyfin, AirVPN, OpenSubtitles) requiring user re-authentication or workflow changes.
