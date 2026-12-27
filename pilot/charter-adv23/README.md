# Charter Brownfield Pilot: Yarrr ADV-23 Recovery Replay

This directory packages an independent, read-only black-box replay of Yarrr's `ADV-23` stall and ghost-state recovery fix between two exact pinned commits:

- **Baseline (broken):** `09488ee15b4eeceeb841c1d9acc274eb2b8b0752`
- **Candidate (fixed):** `b10df51547a0ae943576fcfbd258697c8efefb25` *(pure implementation diff: `df01aff..cc7e90c`)*

All verification runs strictly through compiled `yarrr` binaries, HTTP APIs (`/healthz`, `/api/v1/*`), SQLite state, and synthetic localhost protocol twins (`oracle/holdout_adv23.py`) with zero candidate source imports, zero reliance on candidate unit tests, and zero real media, credentials, or external network access.

## Replay Commands (Disposable Copies Only)

```bash
# 1. Export exact pinned snapshots into a disposable temp directory
TMP=$(mktemp -d)
git archive 09488ee15b4eeceeb841c1d9acc274eb2b8b0752 | tar -x -C "$TMP/base"
git archive b10df51547a0ae943576fcfbd258697c8efefb25 | tar -x -C "$TMP/fixed"

# 2. Build both unmodified binaries
(cd "$TMP/base"  && CGO_ENABLED=0 go build -o "$TMP/yarrr-base" ./cmd/yarrr)
(cd "$TMP/fixed" && CGO_ENABLED=0 go build -ldflags="-X main.Commit=b10df51" -o "$TMP/yarrr-fixed" ./cmd/yarrr)

# 3. Run independent external black-box oracle (baseline must fail behaviorally; candidate must pass)
python3 pilot/charter-adv23/oracle/holdout_adv23.py --binary "$TMP/yarrr-base"
python3 pilot/charter-adv23/oracle/holdout_adv23.py --binary "$TMP/yarrr-fixed"
```

## Observed Evidence Summary

| Check | Baseline `09488ee` | Candidate `b10df51` |
| --- | --- | --- |
| `ghost_blocklist_reconcile` | **FAIL** (requeued ghost row to `queued`; no `/healthz` recovery telemetry) | **PASS** (healed idempotently to `blocklisted`/`nntp_missing_article`, `ghost_blocklists_reconciled=1`) |
| `bounded_escalation_no_retry_storm` | **FAIL** (missing durable `worker_lease_id`/`heartbeat_at`/`recovery_attempts`/`next_retry_at`) | **PASS** (escalated cleanly to terminal `failed`/`recovery_budget_exhausted`) |
| `nntp_wedged_no_progress_and_recovery` | **FAIL** (hung in `downloading` past 58.5s with leaked NNTP conn) | **PASS** (aborted wedged socket, backed off, recovered to `completed` in 76.7s, 0 leaked conns) |
| `progress_and_idle_no_false_positive` | **PASS** (confirms baseline builds, runs, and downloads healthy Usenet cleanly) | **PASS** (zero false recoveries on idle & slow-progressing jobs) |
| `vpn_fail_closed_and_bt_lease` | **FAIL** (VPN fail-closed OK, but missing durable BT `worker_lease_id`/`heartbeat_at`/`active_leases`) | **PASS** (VPN fail-closed preserved + durable BT lease & heartbeat verified) |

## Charter v0 Compatibility Gaps Observed

See `manifest.json` and `evidence/charter_v0_gaps_and_negative_controls.json` for exact CLI outputs:

1. **External oracle files rejected (`GAP-1-EXTERNAL-ORACLE`):** Charter v0 requires `spec.checks[].files` to be plain relative paths inside `--base`.
2. **Go module cache stripped (`GAP-2-BUILD-CACHE-ISOLATION`):** `workspace.run_check` resets `HOME` to an empty temporary directory and omits `GOMODCACHE`/`GOCACHE`, so offline Go builds fail without a build-adapter or read-only cache mount.
3. **Multi-stage brownfield commits (`GAP-3-MULTISTAGE-BROWNFIELD-REPLAY`):** Replaying raw `09488ee..b10df51` under an implementation-only `edit` scope rightly rejects `.spec/` and `scripts/wo/run_holdouts.py` changes; Charter needs staged spec-vs-impl replay.
4. **Sandbox & signed receipts (`GAP-4-SANDBOX-AND-SIGNING`):** Local `charter check` runs unsandboxed without verifier signing keys (`gate release` properly refuses unsigned receipts).
