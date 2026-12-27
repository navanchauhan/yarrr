# Standing Mandate: Performance (Language-Neutral)

## Objective
Keep Usenet/BitTorrent throughput high, API responses snappy for agent workflows, and memory/disk overhead predictable on modest self-hosted hardware (e.g., NAS or small VPS).

## Auto-Ship Envelope (0 Human Interruption)
- Optimizations preserving 100% contract equivalence with no p95 API latency regression > 5% and no peak memory regression > 10% under benchmark load.
- Target baselines (measured against local twins):
  - Read API p95 latency <= 50 ms; search/indexer fan-out bounded by per-indexer timeouts.
  - Idle resident memory <= 150 MB; bounded memory under concurrent Usenet + BitTorrent load (<= 1 GB default soft cap).
  - No background task or file-descriptor leaks over sustained soak runs.
- Passes benchmark regression gates, concurrency/race checks, conformance suite, and external oracle holdouts.

## Escalation Boundaries (Emit 3-Option Decision Card)
- Performance work requiring unpinned or non-portable native toolchain dependencies that break reproducible target builds.
- Caching or concurrency trade-offs that weaken data durability (e.g., disabling SQLite WAL durability guarantees) or AirVPN isolation.
- Regressions exceeding the 5% latency or 10% memory envelope that cannot be mitigated without architectural changes.
