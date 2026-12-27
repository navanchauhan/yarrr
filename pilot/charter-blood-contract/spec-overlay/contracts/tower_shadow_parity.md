# Read-Only Tower Shadow Parity Contract (Post-Offline Conformance Only)

This protocol governs `WO-BLD-05` (**Read-Only Tower Shadow Parity**) and MUST ONLY be executed **after** the independent Blood candidate passes 100% of offline conformance and adversarial checks (`WO-BLD-01`..`WO-BLD-04`) with an accepted Charter receipt.

## Strict Safety & Non-Interference Guardrails

1. **Zero Production Cutover or Service Touch**:
   - Never stop, restart, redeploy, reconfigure, or delete the live Go `yarrr` service on Tower.
   - Preserve tonight's operational recovery check completely untouched.
2. **Isolated Candidate Process & Storage**:
   - Run the Blood candidate (`BLOOD_CPU=generic`, `x86_64-unknown-linux-gnu`) in a dedicated ephemeral temp directory (`/tmp/yarrr-blood-shadow-<run_id>` or isolated container) with its own fresh ephemeral SQLite WAL database.
   - NEVER mount, open, copy, or query the production Yarrr SQLite database.
3. **Read-Only Media Library Mount Only**:
   - Bind-mount the actual Tower media library folders strictly **read-only** (`:ro`) into the isolated shadow candidate.
   - Zero writes, renames, NFO creations, subtitle writes, `.recycle` creations, or deletions to live media directories.
   - Configure shadow candidate root folders with write-guard assertions and ephemeral recycle paths outside the `:ro` mount.
4. **Zero Network Egress, Zero Credentials, Zero External Mutations**:
   - Run with `--network=none` (or strict loopback-only netns) and **zero real credentials** (no AirVPN WG key/API key, no Usenet creds, no TMDB/TVDB/OpenSubtitles/Jellyfin/Trakt/Indexer keys, no Pocket ID prod secrets).
   - `airvpn.enabled=true` with no tunnel configured (verifies fail-closed `paused_vpn_down` / zero egress), `watcher.enabled=false`, `usenet.servers=[]`.
   - Zero downloads, zero seeding, zero background jobs, zero external service mutations, zero VPN interface changes.
5. **Resource Bounds**:
   - Enforce strict container/cgroup memory cap (`<= 1024 MB`), CPU quota, PID limit, and no-new-privileges.
6. **Aggregate-Only Comparison & Privacy Hygiene**:
   - Run `POST /api/v1/library/adopt` on the read-only mounted library inside both an isolated ephemeral Go `b10df51` shadow instance (same `:ro` mount, separate ephemeral DB, zero creds, `--network=none`) and the isolated Blood candidate shadow instance.
   - Compare **ONLY anonymized aggregate counts & structural metrics**:
     - `adopted_movies_count`, `adopted_series_count`, `adopted_episodes_linked_count`, `adopted_media_files_count`, `ignored_trailers_samples_count`, `unparsed_files_count`
     - `files_renamed == 0` (mandatory)
     - `read_api_p95_ms`, `adopt_duration_ms`, `peak_rss_mb`, `open_fds`
     - `readonly_mount_integrity`: verified zero filesystem mutations on host media tree
   - **FORBIDDEN in any committed evidence or logs**: movie/show titles, filenames, directory names, file paths from the real library, IP addresses, usernames, or secrets.
