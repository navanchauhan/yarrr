# Yarrr Go vs Blood Comparative Performance Benchmark Protocol (`WO-BLD-PERF`)

> **Scope & Immutability:** This public benchmark rubric is strictly additive under `WO-BLD-PERF` (gated after `WO-BLD-04` offline `v1` conformance and before `WO-BLD-06` acceptance). It does **not** alter or relax the frozen `v1` contract (`order_rebuild_v1.json`, `sha256:1c0e833d387e0160e44f206bd109a85597e0a2f2de9d582ee443c65f526f99af`) or the frozen `v1` builder archive (`yarrr-blood-builder-package.tar.gz`, `sha256:87e20b5b997947a27498ebc1e3850a5a25db13d0cc08ce57e745d0eb622d12e3`).

## 1. Objective
Produce an objective, reproducible, apples-to-apples performance and resource comparison between:
- **Reference A (Go `b10df51`):** Exact deployed Go baseline `b10df51547a0ae943576fcfbd258697c8efefb25`, release build (`CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w" ./cmd/yarrr`).
- **Candidate B (Blood `v0.0.25`):** Independent Blood rebuild compiled in release mode on pinned `anomalyco/blood@v0.0.25` (`427981f4d5a53da52eaa1f70b75170bd23c2de46`), using `--target linux-x64` + `BLOOD_CPU=generic` for Tower (`x86_64`, `glibc 2.43`, pre-Haswell `sse4_2 avx`, no `avx2`/`bmi2`) and matching host target architecture for off-Tower runs.

No hello-world microbenchmarks, no partial-feature cherry-picking, and no unsupported performance claims.

## 2. Fairness & Equivalence Invariants
1. **Same Hardware & Isolation:** Both binaries run on the exact same host, OS/kernel, CPU architecture, resource limits, fixture seeds, request counts, and CLI flags (`serve --config ... --twin-mode`).
2. **Equivalent Durability & Features:** Both run with SQLite WAL mode (`PRAGMA journal_mode = WAL`), `PRAGMA foreign_keys = ON`, full API auth (`X-Api-Key`), and real on-disk persistence (never `:memory:` or skipped auth/validation).
3. **Interleaved Randomized AB/BA Schedule:** Every workload executes `reps >= 5` paired repetitions in a deterministic seeded randomized balanced AB/BA order (half `A -> B`, half `B -> A`) to neutralize thermal drift, background load, and OS page-cache bias.
4. **Cold vs Warmed Separation:** Cold-start readiness and cold catalog scans are measured on fresh temporary directories/databases and reported separately from warmed steady-state throughput/latency windows.
5. **Correctness Gate (Mandatory):** Every repetition checks HTTP status codes, exact entity counts, canonical sorted output digests, `files_renamed == 0` on adoption, and exact SHA-256 of extracted/relocated media payloads. Any unsupported feature, timeout, crash, or digest mismatch marks that workload **`not_comparable`** (`comparable: false`) and suppresses any speedup ratio.
6. **Build & Binary Metrics Reported Separately:** Executable size (bytes) and clean/incremental compile times are recorded in their own section, never conflated with runtime latency or throughput.
7. **Confound Capture:** Every run records OS, kernel, arch, CPU model/core count/ISA flags, total RAM, load average before/after, PSS availability (`smaps_rollup` on Linux; explicitly noted unavailable on macOS), and environment confounds.

## 3. Workload Suite (`W1`–`W7`, 100% Offline Synthetic Zero-Egress)

| ID | Workload | Fixture & Parameters | Metrics Reported | Correctness Gate |
| --- | --- | --- | --- | --- |
| `W1` | Cold Start & Readiness | Fresh DB + config, `serve --config ... --twin-mode` | `cold_start_ms` (`Popen -> /healthz 200`), `idle_rss_mb`, `idle_pss_mb` (Linux) | `HTTP 200`, `sqlite_wal == true`, valid `HealthStatus` JSON |
| `W2` | API Read Concurrency (Cold & Warmed) | `200` adopted synthetic movies in WAL DB; `concurrency=8`, `40` cold-window + `400` warmed `GET /api/v1/media` | `cold_p50/p95/p99_ms`, `warm_p50/p95/p99_ms`, `throughput_req_s`, `cpu_ms_per_req`, `peak_rss_mb`, `peak_pss_mb` | All `HTTP 200`, `len(items) == 200`, exact canonical SHA-256 of sorted `(title, year)` list |
| `W3` | SQLite Writes & Reopen Durability | `100` sequential real HTTP mutations (`50` root folders + `25` profiles + `25` queued downloads with unique `Idempotency-Key`) + clean stop & reopen | `write_ops_s`, `write_p50/p95/p99_ms`, `reopen_ms`, `cpu_ms_per_op`, `peak_rss_mb` | All `201`/`202`, exact persisted counts verified via `GET` after reopen, `PRAGMA integrity_check == ok` |
| `W4` | Catalog Scan / In-Place Adoption (Cold & Warmed) | `200` synthetic movie folders + `50` trailer/sample decoys (`250` files) | `cold_adopt_ms`, `warm_readopt_ms`, `cpu_ms_per_file`, `peak_rss_mb` | `adopted_files == 200` on cold, `0` trailers adopted, `files_renamed == 0`, exact canonical movie set digest |
| `W5` | Mixed Read/Search/Queue Workload | `concurrency=8`, `24` warmup + `240` mixed requests (`70% GET /api/v1/media`, `15% POST /api/v1/releases/search`, `15% GET /api/v1/downloads`) vs local offline twins | `throughput_req_s`, `p50/p95/p99_ms`, `cpu_ms_per_req`, `peak_rss_mb` | `0` non-200 errors, every release search returns `ranked[0].protocol == "usenet"` with zero canary secret leaks |
| `W6` | Synthetic NNTP Pipeline Throughput | Local TLS NNTP twin serving `4 MiB` (`8 x 512 KiB`) multi-segment yEnc ZIP -> decode -> unpack -> import | `wall_ms`, `throughput_mib_s`, `cpu_ms_per_mib`, `peak_rss_mb` | `status == "completed"`, exact extracted `.mkv` SHA-256 matches source, `.nfo` & `.en.srt` exist; else `not_comparable` |
| `W7` | Synthetic BitTorrent Swarm Throughput | Local pure-Python BEP-3 loopback seeder serving `2 MiB` multi-file torrent over loopback AirVPN -> zero-duplication move-and-seed | `wall_ms`, `throughput_mib_s`, `cpu_ms_per_mib`, `peak_rss_mb` | `status == "seeding"`, `zero_duplication_relocated == true`, `0` video files in staging, exact relocated `.mp4` SHA-256; else `not_comparable` |

## 4. Statistics & Reporting Rules
- For every metric across `reps >= 5`, report: `median`, `iqr` (`Q3 - Q1`), `min`, `max`, `samples` (raw aggregate per-rep values), and (in AB/BA mode) `ratio_b_over_a_median` (paired median of `B_i / A_i`) + `comparable` boolean.
- Never drop outlier samples; keep all raw repetition samples in the JSON evidence artifact.

## 5. Tower Read-Only Library Inventory Comparison (Gated, Post-Offline)
1. **Prefer off-Tower synthetic runs first:** Complete `W1`–`W7` off Tower before considering any Tower run.
2. **Gate:** Requires 100% PASS on `WO-BLD-04` (`v1` checks `01..06`).
3. **Strict Non-Interference:** Never benchmark the active production `yarrr` service, never share its DB/WAL, never restart/redeploy it, never enable watcher/scheduler or providers, and never write to live media.
4. **Sequential Bounded Runs:** Run separate isolated Go `b10df51` and Blood (`BLOOD_CPU=generic`) copies strictly **sequentially** (never competing for disk I/O), each with its own fresh ephemeral writable temp DB, `:ro` media mount, `--network=none`, cgroup CPU/RAM (`<= 1024 MB`) and wall-time caps.
5. **Privacy Hygiene:** Report **only** anonymized aggregate counts, durations, latency percentiles, CPU time, and RSS/PSS — never real media titles, paths, or filenames.
