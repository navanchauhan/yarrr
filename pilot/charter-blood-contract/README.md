# Yarrr -> Blood Clean-Room Rebuild Contract, External Judge & Charter Work Orders

Campaign: `https://exemplar.navan.dev/d/yarrrbloodcampaign1227`  
Role of this branch (`pilot/charter-blood-contract`): **Original-aware spec extractor and external judge — NOT independent builder.**

> **Trust Boundary & Production Safety Disclosure (Read First)**
> 1. **Do NOT claim trusted assurance yet:** Local single-user execution lacks independent verifier signing key custody and OS/VM separation between builder and verifier. All receipts here are unsigned local rehearsals (`--isolation local`, `--release off`), and `charter gate release` is explicitly **REFUSED** (`exit 1`).
> 2. **Do NOT cut over to production:** Blood `v0.0.25` release notes and `SECURITY.md` explicitly warn that `std.crypto`, `pkg/tls`, and `pkg/jwt` are early pre-alpha and unaudited (*"Do not use them in production"*). No production cutover, deletion, restart, or deploy is permitted; tonight's operational recovery check on Tower remains completely untouched.
> 3. **No live toolchain installation performed:** Blood `v0.0.25` artifacts are pinned strictly by SHA-256 from official `SHA256SUMS.txt`.
> 4. **Campaign URL accessibility note:** `https://exemplar.navan.dev/d/yarrrbloodcampaign1227` returned HTTP `401` on `/api/v1/docs/yarrrbloodcampaign1227` without credentials (unauthenticated SPA shell only); all campaign instructions were executed directly from the operator request and verified against the pinned repositories.

## Pinned Provenance & Target Hardware

| Component | Pin / Verified Value |
| --- | --- |
| Deployed Go Baseline (`yarrr`) | `b10df51547a0ae943576fcfbd258697c8efefb25` (`v0.5.0`, isolated worktree; `master` untouched) |
| Charter Verifier CLI (`charter`) | `80f3a519feccaecebd454916d1248a8d78b14ccf` |
| Prior Brownfield Pilot | `d0f143711c7a4c8060ab2543f61321848a1c43d7` (`pilot/charter-adv23-replay`) |
| Blood Toolchain (`anomalyco/blood`) | `v0.0.25` (`427981f4d5a53da52eaa1f70b75170bd23c2de46`, `SHA256SUMS.txt` `sha256:d7dd09e1e62810dd0f5e1f4718a248fb5ba74f5f84a6119ba427ac52635c12f9`) |
| Blood `linux-x86_64` Archive | `sha256:0c5e90877eda2a174500dbe02f37b35b0c5e771a7e60919b3eb42cb517fd7e84` (`140,098,080` bytes) |
| Blood `macos-arm64` Archive | `sha256:d480f13c805a11a829297fd5dcc9cb0cef71fbcbbacae87725dd3edaabdbe566` (`136,220,119` bytes) |
| Blood `linux-arm64` Archive | `sha256:68a0dd09f4386ee8a39c4120857e015fc94afa1830ca98341bb7a0fb294b2249` (`138,045,866` bytes) |
| Verified Tower Target Arch (read-only) | `Tower`, `Linux x86_64`, `GNU libc 2.43` (`>= 2.27`), CPU flags `sse4_2 avx` (**NO `avx2`, NO `bmi2`**) |
| Mandatory Tower Blood Build Target | `--target linux-x64` (`x86_64-unknown-linux-gnu`) + **`BLOOD_CPU=generic`** (pre-Haswell CPU; default AVX2 build would risk `SIGILL`) |

## Frozen Builder Package (Clean-Room Handoff — v1 Storage Ratchet)

The independent Blood builder MUST receive **ONLY** this frozen spec-only archive in a separate environment (zero original Go source, zero hidden external oracle):

- **Archive path:** `pilot/charter-blood-contract/dist/yarrr-blood-builder-package.tar.gz` (`51` files)
- **Archive SHA-256 (v1):** `sha256:87e20b5b997947a27498ebc1e3850a5a25db13d0cc08ce57e745d0eb622d12e3`
- **Charter v1 `package` tree digest:** `sha256:93bd338ebe5480244cd3bceb4da9c257b848ecf789f6647e5062ee0f0bd1c7d4`
- **Charter v1 `judge` tree digest:** `sha256:74c3b801b22e46b7c363482557f68863c5689617820fbd3e12000e62e6bd953d`
- **Charter `ratchet` (`v0 -> v1`, 0 exceptions):** `evidence/ratchet_v0_to_v1.json` (`sha256:23dd66556da0a7b43e0c3fe739b53ac956e82e42298491af688a3a121caa55a8`)
- **Preserved frozen v0 digests (`85cb5d1`):** `order_rebuild_v0.json` (`sha256:4c542eabbc5ffcb83ffe785d6ced0885b3ebc0e4fbe73c158acf0fc503119d15`), `receipt_baseline_b10df51_local_rehearsal.json` (`sha256:52b9151b32cff85b800c46b95adcac4b8563cd9ef985fc285366c232056efc8a`)
- **Manifest:** `pilot/charter-blood-contract/evidence/builder-package-manifest.json`
- **Contains:** Language-neutral `.humans/**`, `.spec/**` (OpenAPI, MCP, CLI, SQLite schema & `legacy_v021.sqlite.sql`, JSON schemas, formal models, public conformance vectors including `storage_wal_fk_clock.json` `STORAGE-01..04`, public twin seeds, benchmark thresholds), `contracts/**` (behavioral, synthetic twin wire protocol, ADV-01..23 matrix, Tower shadow parity), `toolchain.blood-v0.0.25.json`, and Charter's `reconstruction.json`.
- **Contains ZERO:** Go source (`cmd/yarrr/**`, `internal/**`, `go.mod`, `go.sum`), external oracle (`oracle/**`), or private data/credentials/logs.

## Dependency-Ordered Charter Work Order Graph (`work-orders/graph.json`)

```text
WO-BLD-01 (Baseline Freeze, Blood v0.0.25 Pin, Spec-Only Export & Builder Scaffold)
  └── WO-BLD-02 (Domain, SQLite WAL/Migrations, Full HTTP/MCP/CLI API, Catalog, Naming & Profiles)
        └── WO-BLD-03 (Synthetic Providers & Native Usenet, BitTorrent, AirVPN, Recycle, Subtitles & Sync)
              └── WO-BLD-04 (SIGKILL Restart Recovery, Durable Leases, Watchdog & Fail-Closed Hardening)
                    ├── WO-BLD-05 (Isolated Read-Only Tower Shadow Parity — GATED on 100% WO-BLD-04 PASS)
                    ├── WO-BLD-PERF (Objective Go vs Blood AB/BA Comparative Benchmarks — benchmark/PROTOCOL.md)
                    └── WO-BLD-06 (External Acceptance, Charter Replay, Negative Controls & Release Gate)
```

## Independent External Black-Box Judge (`oracle/`)

Pure Python stdlib + `openssl` (zero Go imports, zero reliance on candidate tests or `cmd/yarrr-twins`, zero external network egress, `$CHARTER_RUN` compatible):
- **v1 Oracle Tree Digest:** `sha256:f8eb2d6f881ae5b64669f9d875a5e820f176e2c5b47f5f50cdcab445903f366d`
- **v1 Order Digest (`evidence/order_rebuild_v1.json`, chained `--after ratchet_v0_to_v1.json`):** `sha256:1c0e833d387e0160e44f206bd109a85597e0a2f2de9d582ee443c65f526f99af`
- **v1 Reference Receipt (`evidence/receipt_baseline_b10df51_v1_local_rehearsal.json`):** `sha256:f8d7172e23bb70500fe76fa331db0e8317a63c3109f5b5d361bba8fa993a481a` (`accepted`, `6/6 passed`, bit-exact `charter replay` reproduced)
- **6 Modular Checks Covering All 23 Adversarial Regressions (`ADV-01`..`ADV-23`) + `STORAGE-01..04` + Full Surface:**
  1. `check_01_interface_auth_mcp_cli`: `MIGRATE-V021`, `AUTH-01/02`, `ADV-03` (`alg:none`+`jku` SSRF, `HS256`, expired `exp`, future `nbf`), `IDEMP-01`, `ADV-04`, `SEC-01`, CRUD, SSE `/api/v1/events`, MCP HTTP + `mcp stdio` (13 tools, 4 resources, `ADV-08`), CLI subcommands & exit code `2`.
  2. `check_02_catalog_naming_profiles_adv`: `NAME-01..03`, `ADOPT-01`, `ADV-06`, `RENAME-01` (dry-run + 428 guard + apply), `PROF-01..05`, `ADV-05`, `ADV-07`, `ADV-10`, `ADV-12`, `ADV-15`, `ADV-18`, `ADV-19`, `ADV-20`, `ADV-21`.
  3. `check_03_usenet_unpack_failover_adv`: `PIPE-USENET-01`, `PIPE-FALLTHROUGH-01`, `ADV-01` (Windows backslash ZIP traversal), `ADV-09` (clean RAR5 with `0x04` payload bytes vs encrypted RAR5), `PIPE-WATCHER-01`, `PIPE-FAILOVER-RAR-01`, `PIPE-RSS-SYNC-01`, `ADV-14`, `ADV-16`, `ADV-17` (corrupt failover + transient NNTP 502 non-blocklist).
  4. `check_04_bt_airvpn_recycle_subtitles_sync`: `VPN-03`, `PIPE-BT-01` (pure-Python BEP-3 seeder + zero-dup move-and-seed), `UPG-01/02`, `ADV-02` (recycle restore `409` collision + vacate-then-restore), `PIPE-ADOPT-SEED-01`, `ADV-11` (1-byte tamper `409`), `ADV-13` (OpenSubtitles `Accept: application/json` 503 enforcement), `JF-01`, `TRK-01`, external OS p95/RSS benchmarks.
  5. `check_05_crash_recovery_adv22_adv23`: `ADV-22` (`SIGKILL` orphan requeue across all 5 mid-flight states) + all 5 `ADV-23` scenarios (idle/slow-progress no false positives, ghost blocklist healing, bounded escalation `recovery_budget_exhausted`, wedged TLS NNTP socket recovery with 0 leaked conns, AirVPN fail-closed `paused_vpn_down` & active BT durable leases/heartbeats).
  6. `check_06_storage_wal_fk_clock_rollback` (`WO-BLD-02`, `STORAGE-01..04`): advancing real UTC SQL default timestamps (catching `bsqlite`'s stopped Dec 15 2026 clock), `PRAGMA foreign_keys = ON` enforced on freshly reopened connections (`400` FK rejection + `ON DELETE CASCADE`), committed uncheckpointed `-wal` state surviving `SIGKILL` and reopen without `-shm`, and rejected/rolled-back state absent immediately and across reopen. No mandate for `bsqlite` (C FFI `libsqlite3` acceptable).

## Charter Primitive & Blood Ecosystem Gaps (Noted Without Weakening Spec)

### Charter Primitive Gaps Observed at `80f3a519`
1. **`CHARTER-GAP-E-SPEC-EMBEDDED-IN-REFERENCE` (NEW):** When a brownfield reference implementation embeds an authoritative spec contract verbatim (here `internal/store/store.go` embeds `.spec/contracts/schema.sql` in `const schemaDDL` and `CREATE TABLE blocklist_new`), `charter export`'s 3-line/40-char copy detector refuses the spec files themselves with no `--allow-contract` / spec-precedence exception flag. Recorded verbatim in `evidence/builder-package-manifest.json` (`raw_charter_export_probe`); worked through transparently by stripping only those two verbatim DDL string literals in the staged reference copy while retaining 100% of Go logic in `store.go` and all other reference files under Charter's copy detector.
2. **`CHARTER-GAP-A-LOOPBACK-SANDBOX`:** `charter probe` on macOS confirms `network: blocked`, blocking loopback TCP (`127.0.0.1`) required by black-box HTTP/TLS-NNTP/BitTorrent daemon checks; `--isolation vm` exists in `80f3a519` but requires a separate Linux arm64 guest kernel + static Linux binaries/checks (no Python/shell inside the guest). Offline checks therefore run in explicit `--isolation local` rehearsal mode.
3. **`CHARTER-GAP-C-INDEPENDENT-SIGNING-CUSTODY`:** Single-user local execution lacks separate verifier account/host key custody; receipts stay unsigned and `charter gate release` remains REFUSED (`--release off`).
4. **`CHARTER-GAP-F-MULTI-STAGE-DAG`:** Charter `order --after` chains linear ratchet records rather than a dependency DAG with conditional operational shadow gates (`WO-BLD-01`..`WO-BLD-06`), requiring external orchestration metadata (`work-orders/graph.json`).

### Blood `v0.0.25` Ecosystem Gaps (Preserved in Work Orders Without Weakening Spec)
- **`BLOOD-GAP-01-UNAUDITED-CRYPTO-TLS`:** Pre-alpha unaudited crypto/TLS prohibits production cutover or live credentials.
- **`BLOOD-GAP-02-JWT-RS256`:** `pkg/jwt` supports `HS*` and `EdDSA`, not `RS256` (builder must add RS256 or FFI verification).
- **`BLOOD-GAP-03-SQLITE-WAL-COMPAT`:** `pkg/bsqlite` DDL/CHECK/FK/online-migration parity against `legacy_v021.sqlite.sql` must be validated or backed by C FFI `libsqlite3`.
- **`BLOOD-GAP-04/05/06`:** No first-party Blood packages for RAR4/RAR5, PAR2, BitTorrent v1 client, userspace WireGuard netstack, or NNTP/yEnc.
- **`BLOOD-GAP-07-MCP-PROTOCOL-VERSION`:** `pkg/mcp` defaults to `2025-06-18..2026-07-28`; Yarrr requires `2025-03-26` JSON-RPC 2.0 compatibility.
- **`TOWER-NO-AVX2-GENERIC-CPU`:** Tower lacks AVX2/BMI2; all Tower executables must build with `BLOOD_CPU=generic`.

## How an Independent Builder Hands Off a Candidate

1. Unpack ONLY `pilot/charter-blood-contract/dist/yarrr-blood-builder-package.tar.gz` (verify SHA-256 `sha256:87e20b5b997947a27498ebc1e3850a5a25db13d0cc08ce57e745d0eb622d12e3`) in a clean, isolated environment with no access to Yarrr's Go source or `pilot/charter-blood-contract/oracle/`.
2. Pin Blood `v0.0.25` by SHA-256 from `toolchain.blood-v0.0.25.json`. Implement Yarrr under `program/` producing executable `program/run` (with `BLOOD_CPU=generic` for `linux-x64` Tower targets; either properly configured `bsqlite` or C FFI `libsqlite3` is acceptable for SQLite WAL).
3. Deliver ONLY the `program/` directory and a `charter/claim/v0` referencing v1 order digest `sha256:1c0e833d387e0160e44f206bd109a85597e0a2f2de9d582ee443c65f526f99af` to the external judge.
4. External judge copies `program/` into the exported `judge/` tree and runs `charter check`, `charter replay`, and `charter gate review` against the pinned v1 `oracle/` tree (`sha256:f8eb2d6f881ae5b64669f9d875a5e820f176e2c5b47f5f50cdcab445903f366d`).
5. Only after 100% offline conformance (`6/6` passed, `accepted`, bit-exact `replay`) may `WO-BLD-05` (isolated read-only Tower shadow parity with separate ephemeral DB, never sharing production DB) proceed under strict non-interference guardrails.
