# Charter Brownfield Pilot: Yarrr ADV-23 Recovery Replay

This directory reconciles Yarrr's `ADV-23` brownfield pilot with **Charter public `main` (`aac3de34722a8c96a2ce92a5e6635a305a50d3e2`)**, using Charter's native `discover`, `probe`, `adopt`, `ratchet`, `order --after`, `check`, `replay`, `gate`, `REPOSITORY@COMMIT`, `--oracle`, and `--build` interfaces.

> **Trust & Rehearsal Disclosure (Not Trusted / Not for Release)**
> - **Unsandboxed local rehearsal only (`--isolation local`):** `charter probe` on macOS confirms `network: blocked` under `sandbox-exec` (and denies `/opt/homebrew/etc` needed by `openssl req`). Because the black-box oracle spawns the real `yarrr` binary against synthetic `127.0.0.1` HTTP, TLS-NNTP, and BitTorrent fixtures, behavioral checks ran explicitly with `--isolation local` against loopback-only synthetic twins.
> - **Offline sandbox build verified:** `charter adopt --isolation sandbox --allow-read "$GOMODCACHE"` built the baseline binary cleanly (`exit 0`) with bit-for-bit identical artifact digest `sha256:4a32fecd72f6a4b46b0395d5006d8e9cafa776033003e7c5302fa0abb8e974e7` as `--isolation local`.
> - **Unsigned / Release disabled (`--release off`):** Single-user local execution lacks independent verifier key custody. Receipts are unsigned, `--release off` is enforced in the order, and `charter gate release` is explicitly refused (`exit 1`).

## Pinned Commits & Oracle Integrity

- **Baseline (pre-ADV-23):** `09488ee15b4eeceeb841c1d9acc274eb2b8b0752`
- **Stage 1 Spec Ratchet (`.spec/**` only):** `df01aff2e07ef2696bf2584e78474176145d9efa`
- **Stage 2 Implementation (`cmd/yarrr/main.go`, `internal/**`):**
  - `a32ce4c18b5d1f2d4647c98338172b842c1c8833` (`WO-0047`: NNTP deadlines & monotonic no-progress watchdog)
  - `cc7e90cd7329223a93c939a3a5613f2aac3da53b` (`WO-0048`: atomic blocklist tx, worker leases, durable heartbeats, bounded recovery/escalation, `/healthz` recovery metrics)
- **Final Deployed Commit (adds `scripts/wo/run_holdouts.py`):** `b10df51547a0ae943576fcfbd258697c8efefb25`
- **Preserved External Black-Box Oracle:** `pilot/charter-adv23/oracle/holdout_adv23.py`
  - File SHA-256: `sha256:978ad886fae9a5e3c8987028de45b81de3064cb9be2734ee9337f90733b98964` (unchanged from `dbe5574`)
  - Charter `--oracle` Tree Digest: `sha256:fc5397973155a6f260e5ca8818b8eb8146e3712d948c5a0cbac1abe46cbd73af`

## Reproducible Charter `aac3de34` Commands (Local Rehearsal)

```bash
# Point PYTHONPATH at a read-only checkout of Charter main @ aac3de34722a8c96a2ce92a5e6635a305a50d3e2
export PYTHONPATH="/path/to/charter/src"
REPO="/path/to/yarrr"
ORACLE="$REPO/pilot/charter-adv23/oracle"
OUT="$(mktemp -d)"

# Generate host-local offline build.json from portable template (never commit host paths)
GOROOT="$(go env GOROOT)"
GOMODCACHE="$(go env GOMODCACHE)"
sed -e "s|<GOROOT>|$GOROOT|g" -e "s|<GOMODCACHE>|$GOMODCACHE|g" \
  pilot/charter-adv23/build.charter-v0.template.json > "$OUT/build.json"

# 0. Probe sandbox capabilities & discover brownfield inventory on exact baseline commit
python3 -m charter probe
python3 -m charter discover "$REPO@09488ee15b4eeceeb841c1d9acc274eb2b8b0752" --out "$OUT/discover.json"
python3 -m charter lint pilot/charter-adv23/spec-baseline.charter-v0.json
python3 -m charter lint pilot/charter-adv23/spec-adv23.charter-v0.json

# 1. Verify offline deterministic build inside sandbox (build passes; TCP check blocked on macOS)
python3 -m charter adopt pilot/charter-adv23/spec-baseline.charter-v0.json \
  --tree "$REPO@09488ee15b4eeceeb841c1d9acc274eb2b8b0752" \
  --run progress_and_idle_no_false_positive \
  --oracle "$ORACLE" --build "$OUT/build.json" \
  --isolation sandbox --allow-read "$GOMODCACHE" \
  --out "$OUT/adoption-sandbox-probe.json"

# 2. Adopt baseline contract on 09488ee (local rehearsal)
python3 -m charter adopt pilot/charter-adv23/spec-baseline.charter-v0.json \
  --tree "$REPO@09488ee15b4eeceeb841c1d9acc274eb2b8b0752" \
  --run progress_and_idle_no_false_positive \
  --oracle "$ORACLE" --build "$OUT/build.json" \
  --isolation local --out "$OUT/adoption-baseline.json"

# 3. Ratchet spec across exact spec-only commit 09488ee..df01aff
python3 -m charter ratchet \
  pilot/charter-adv23/spec-baseline.charter-v0.json \
  pilot/charter-adv23/spec-adv23.charter-v0.json \
  --from "$REPO@09488ee15b4eeceeb841c1d9acc274eb2b8b0752" \
  --to "$REPO@df01aff2e07ef2696bf2584e78474176145d9efa" \
  --scope ".spec/**" \
  --from-oracle "$ORACLE" --to-oracle "$ORACLE" \
  --out "$OUT/ratchet.json"

# 4. Issue Stage 2 implementation order on df01aff (baseline fails all 4 new ADV-23 checks; release off)
python3 -m charter order pilot/charter-adv23/spec-adv23.charter-v0.json \
  --base "$REPO@df01aff2e07ef2696bf2584e78474176145d9efa" \
  --after "$OUT/ratchet.json" \
  --edit cmd/yarrr/main.go --edit "internal/**" \
  --run progress_and_idle_no_false_positive \
  --run ghost_blocklist_reconcile \
  --run bounded_escalation_no_retry_storm \
  --run nntp_wedged_no_progress_and_recovery \
  --run vpn_fail_closed_and_bt_lease \
  --oracle "$ORACLE" --build "$OUT/build.json" \
  --release off --isolation local --out "$OUT/order.json"
ORDER_DIGEST="$(python3 -m charter order ...)" # sha256:06394a8e49aef39d3665eb198b35787f616546d74810194f5a121700cb3ba74f

# 5. Check pure implementation candidate cc7e90c & independently replay the receipt
python3 -m charter check "$OUT/order.json" \
  --digest "$ORDER_DIGEST" \
  --base "$REPO@df01aff2e07ef2696bf2584e78474176145d9efa" \
  --candidate "$REPO@cc7e90cd7329223a93c939a3a5613f2aac3da53b" \
  --claim pilot/charter-adv23/claim-cc7e90c.charter-v0.json \
  --oracle "$ORACLE" --isolation local --receipt "$OUT/receipt.json"

python3 -m charter replay "$OUT/order.json" \
  --digest "$ORDER_DIGEST" \
  --base "$REPO@df01aff2e07ef2696bf2584e78474176145d9efa" \
  --candidate "$REPO@cc7e90cd7329223a93c939a3a5613f2aac3da53b" \
  --claim pilot/charter-adv23/claim-cc7e90c.charter-v0.json \
  --oracle "$ORACLE" --receipt "$OUT/receipt.json" --isolation local

# 6. Gate checks (review allowed in unsigned local mode; release refused)
python3 -m charter gate review "$OUT/order.json" "$OUT/receipt.json" \
  --digest "$ORDER_DIGEST" --candidate "$REPO@cc7e90cd7329223a93c939a3a5613f2aac3da53b"
python3 -m charter gate release "$OUT/order.json" "$OUT/receipt.json" \
  --digest "$ORDER_DIGEST" --candidate "$REPO@cc7e90cd7329223a93c939a3a5613f2aac3da53b" # exit 1 (refused)

# 7. Independent adopt verification on final deployed commit b10df51
python3 -m charter adopt pilot/charter-adv23/spec-adv23.charter-v0.json \
  --tree "$REPO@b10df51547a0ae943576fcfbd258697c8efefb25" \
  --run progress_and_idle_no_false_positive \
  --run ghost_blocklist_reconcile \
  --run bounded_escalation_no_retry_storm \
  --run nntp_wedged_no_progress_and_recovery \
  --run vpn_fail_closed_and_bt_lease \
  --oracle "$ORACLE" --build "$OUT/build.json" \
  --isolation local --out "$OUT/adoption-final.json"
```

## Observed Evidence Summary (`evidence/charter_aac3de34_rehearsal.json`)

| Step | Target | Exit | Verdict / Digest |
| --- | --- | --- | --- |
| `probe` | host macOS sandbox | `0` | `read_work/write_scratch: allowed`; `write_work/read_outside/write_outside/network: blocked` |
| `discover` | `09488ee` | `0` | `tree: sha256:a0020af1...`, `unsupported: []` |
| `adopt` (sandbox probe) | `09488ee` | `1` | **build passed** (`sha256:4a32fecd...`), check blocked by macOS sandbox (`openssl`/TCP) |
| `adopt` (baseline) | `09488ee` | `0` | **`holds`** `sha256:794dc3b7...` (`1/1` baseline check passed) |
| `ratchet` | `09488ee..df01aff` | `0` | `sha256:5c2a42dc...` (added 4 ADV-23 behaviors under `.spec/**`) |
| `order --after` | `df01aff` | `0` | `sha256:06394a8e...` (`1/5` baseline pass; **all 4 new ADV-23 checks failed behaviorally**) |
| `check` | `df01aff..cc7e90c` | `0` | **`accepted`** `sha256:57a8f27c...` (`build: sha256:13b9f116...`, **5/5 checks passed**) |
| `replay` | `receipt-cc7e90c` | `0` | **`reproduced`** (identical `sha256:13b9f116...` + 5/5 checks passed) |
| `adopt` (final) | `b10df51` | `0` | **`holds`** `sha256:615b92b2...` (identical `sha256:13b9f116...` + 5/5 checks passed) |
| `gate review` | `cc7e90c` | `0` | `review permitted` (`signed by: not established; local mode`) |
| `gate release` | `cc7e90c` | `1` | **`refused`**: `release is off in this order` |

### Negative Controls Verified (`10/10` Refused or Rejected, `exit 1`)

- `NC1`: Mixed spec+impl commit (`09488ee..cc7e90c`) passed to `ratchet` → refused (`cmd/yarrr/main.go`, `internal/**` outside `.spec/**`).
- `NC2`: Weakened guarantee (`progress_and_idle_no_false_positive` removed) in `ratchet` → refused without `--exception`.
- `NC3`: Out-of-scope candidate `b10df51` under Stage 2 impl order → rejected (`violation: outside edit scope: scripts/wo/run_holdouts.py`).
- `NC4`: Tampered external oracle directory → refused (`the oracle does not match the one pinned in the order`).
- `NC5`: Forged `claim.changed_paths` → rejected (`the claimed paths differ from the paths that changed`).
- `NC6`: Forged `claim.order` digest → rejected (`the claim is for a different order`).
- `NC7`: Post-receipt candidate swap (`b10df51` against receipt for `cc7e90c`) → refused (`the receipt is for different work than the candidate given`).
- `NC8`: `gate review` on rejected receipt → refused.
- `NC9`: `gate review` on receipt with forged `verdict=accepted` → refused.
- `NC10`: `replay` on receipt with forged `build.artifact` digest → refused (`the receipt does not match a new run: build`).

## Remaining Charter `aac3de34` Capability Gaps

1. **Loopback TCP & tool config inside macOS sandbox (`GAP-A-LOOPBACK-SANDBOX`):** `sandbox-exec` blocks localhost TCP (`network: blocked`) and `/opt/homebrew/etc`, so black-box HTTP/TLS-NNTP/BitTorrent daemon tests need a loopback-only disposable VM/network-namespace runner (no external internet) or Unix-socket test adapters.
2. **Portable offline cache declaration (`GAP-B-PORTABLE-CACHE-DECLARATION`):** Charter strips `GOMODCACHE`/`GOROOT`/`GOCACHE` and rejects `--allow-read` in `local` mode, requiring callers to materialize host-specific paths into `build.json` instead of declaring a portable named cache mount.
3. **Independent verifier key custody (`GAP-C-INDEPENDENT-SIGNING-CUSTODY`):** Single-user local rehearsal cannot hold an independent verifier signing key; `release` must stay `off`.
4. **Post-impl repo-resident holdout commits (`GAP-D-REPO-HOLDOUT-STAGE`):** Commits like `cc7e90c..b10df51` that only add repo-resident holdout scripts (`scripts/wo/run_holdouts.py`) are rightly rejected by an impl-only edit scope and must either stay in the external `--oracle` tree or be staged as a separate ratchet.
