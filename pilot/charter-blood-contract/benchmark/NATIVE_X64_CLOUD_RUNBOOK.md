# Native Off-Tower Linux `x86_64` Comparative Benchmark Runbook (`WO-BLD-PERF-NATIVE-X64`)

> **Scope & Immutability:** Strictly additive execution runbook for running the correctness-gated interleaved AB/BA benchmark (`W1`–`W7`) natively on an independent off-Tower `x86_64` Linux cloud host. Does **not** touch Tower, Coolify, live media, production databases, live providers, credentials, or frozen `v0`/`v1`/`v2` contracts, orders, receipts, or `oracle/*`.

## 1. Exact Pinned Inputs

| Input | Pin |
| --- | --- |
| Public controller repo & branch | `https://github.com/navanchauhan/yarrr.git` branch `pilot/charter-blood-contract` (exact commit recorded in handoff reply) |
| Reference A (Go baseline source) | Commit `b10df51547a0ae943576fcfbd258697c8efefb25` (unmodified on `master` and as ancestor of `pilot/charter-blood-contract`) |
| Candidate B (Blood source checkpoint) | `pilot/charter-blood-candidate` commit `a3a069a4e99be167adbbeed730cb1adf2bcfe910`, tree `93cbf01bb83f99e1c97344416ab0b61c6fc916cd` (Blood `v0.0.25`, `--target linux-x64`, `BLOOD_CPU=generic`) |
| Candidate B private bundle (retained by Root) | `yarrr-blood-round9-binary-checkpoint.tar.gz`, `882,678` bytes, `sha256:130483b848c3b8729524eeac05b0156eab258a4db087c4043a29d910f1a3f36c` |
| Candidate B native ELF (`program/yarrr`) | `1,588,376` bytes, `sha256:4cf26a511a1a67579a19e52cfddca2ea8f3532cb3548ef785bfdfef2e8f372cd`, `x86_64`, `max GLIBC_2.34`, `OPENSSL_3.0.0` |
| Pinned `v2` Charter Order | `pilot/charter-blood-contract/evidence/order_rebuild_v2.json` (`sha256:64258d90bb633b2daab66af7b3a81bbf4cc0391f193c44b890de0ccd38d59685`) |

## 2. Required Files from Repo (Source-Only, Zero Binaries)

From a clean checkout of `pilot/charter-blood-contract` at the pinned commit:
- `pilot/charter-blood-contract/benchmark/bench_driver_native_x64.py` (portable native Linux `x86_64` driver)
- `pilot/charter-blood-contract/benchmark/PROTOCOL.md` (rubric & invariants)
- `pilot/charter-blood-contract/oracle/judge.py` and `pilot/charter-blood-contract/oracle/twins.py` (offline loopback synthetic twins & config writer)
- `.spec/twins/seeds/*.seed.json` (public synthetic fixture seeds)
- Go baseline source at exact commit `b10df51547a0ae943576fcfbd258697c8efefb25` (`cmd/yarrr/**`, `internal/**`, `go.mod`, `go.sum`)

## 3. Cloud Host Prerequisites (Native `x86_64` Linux)

- **Architecture:** Native `x86_64` Linux (`uname -m == x86_64`, no Rosetta/QEMU emulation; enforced automatically by `--require-native`).
- **Python & OpenSSL:** `python3 >= 3.10` (stdlib only — zero PyPI packages required) + `openssl` CLI (for ephemeral loopback TLS cert generation in synthetic NNTP/HTTP twins) + `readelf` (optional, from `binutils`, for ELF `DT_NEEDED` audit).
- **Go Toolchain (for building Reference A `b10df51`):** Go `>= 1.24` (record `go version` separately; offline after module cache or standard Go build).
- **Blood Runtime Shared Libraries (for executing Candidate B `a3a069a4`):**
  - `libc.so.6` (`GLIBC >= 2.34`)
  - `libcrypto.so.3` & `libssl.so.3` (`OPENSSL_3.0.0`)
  - `libsqlite3.so.0` (loaded dynamically via `dlopen`)
  - `libarchive.so.13` (loaded dynamically via `dlopen`)

Quick runtime library check (read-only):
```bash
python3 -c 'import ctypes; [ctypes.CDLL(x) for x in ("libc.so.6","libcrypto.so.3","libssl.so.3","libsqlite3.so.0","libarchive.so.13")]; print("ALL_5_RUNTIME_LIBS_OK")'
```

## 4. Portability & Fairness Fixes Included in `bench_driver_native_x64.py`

1. **Full Linux `/proc` Process-Tree Accounting (`RSS`, `PSS`, `CPU`):** Go `b10df51` runs as `1` process; Blood `a3a069a4` spawns a child worker process (`serve_with_worker`, `max_process_count: 2`). The driver sums `VmRSS`, `/proc/<pid>/smaps_rollup` `Pss`, and `utime + stime + cutime + cstime` across the entire process tree rooted at the candidate PID, eliminating multi-process undercounting.
2. **Accurate ELF Binary Size & SHA-256 Inspection:** Resolves thin POSIX wrappers (`program/run` `92` bytes -> sibling `program/yarrr` `1,588,376` bytes) so binary size and `--verify-elf-sha-b` check the actual native ELF.
3. **Process-Group Cleanup:** Starts each candidate in its own session (`start_new_session=True`) and terminates the full process group (`SIGTERM` -> `SIGKILL`) between every AB/BA repetition.
4. **Hard Guards:** `--require-native` refuses emulated/non-`x86_64` hosts (`exit 2`); `--require-loopback-only` refuses execution unless `/sys/class/net` contains only `["lo"]` (`exit 2`); any failed correctness gate marks the workload `not_comparable` and suppresses speedup ratios.
5. **Sanitized Output:** Strips user home/temp paths and emits only anonymized aggregate metrics, medians/IQR/min/max/raw samples, paired `B/A` ratios, host/cgroup confounds, and separate binary/compile provenance.

## 5. Step-by-Step Native Cloud Execution Commands

### Step A — Checkout Repo & Build Exact Pinned Go `b10df51` (Native `linux/amd64` Release)

```bash
WORK=/tmp/yarrr-native-bench
rm -rf "$WORK" && mkdir -p "$WORK/go-bin" "$WORK/blood-bin" "$WORK/out"

# 1. Clone repo and checkout the exact benchmark kit commit on pilot/charter-blood-contract
git clone https://github.com/navanchauhan/yarrr.git "$WORK/repo"
git -C "$WORK/repo" checkout pilot/charter-blood-contract
# Verify ancestor commit b10df51547a0ae943576fcfbd258697c8efefb25 is present
git -C "$WORK/repo" rev-parse --verify b10df51547a0ae943576fcfbd258697c8efefb25

# 2. Extract exact pinned Go baseline b10df51 into an isolated build tree & measure clean compile time separately
mkdir -p "$WORK/go-src"
git -C "$WORK/repo" archive b10df51547a0ae943576fcfbd258697c8efefb25 | tar -x -C "$WORK/go-src"
go version
T0_MS=$(python3 -c 'import time; print(int(time.perf_counter()*1000))')
(cd "$WORK/go-src" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -a -trimpath -buildvcs=false -ldflags="-s -w" \
  -o "$WORK/go-bin/run" ./cmd/yarrr)
T1_MS=$(python3 -c 'import time; print(int(time.perf_counter()*1000))')
GO_COMPILE_MS=$((T1_MS - T0_MS))
echo "GO_COMPILE_MS=$GO_COMPILE_MS"
sha256sum "$WORK/go-bin/run"
```

### Step B — Verify & Safely Extract Exact Accepted Blood `a3a069a4` Bundle

Set `BLOOD_BUNDLE=/path/to/yarrr-blood-round9-binary-checkpoint.tar.gz`:

```bash
python3 - "$BLOOD_BUNDLE" "$WORK/blood-bin" <<'PY'
import hashlib, pathlib, sys, tarfile
bundle = pathlib.Path(sys.argv[1])
dest = pathlib.Path(sys.argv[2])
got_arc = hashlib.sha256(bundle.read_bytes()).hexdigest()
assert got_arc == "130483b848c3b8729524eeac05b0156eab258a4db087c4043a29d910f1a3f36c", f"bundle SHA mismatch: {got_arc}"
with tarfile.open(bundle, "r:gz") as tf:
    for m in tf.getmembers():
        assert not m.issym() and not m.islnk(), f"rejected link: {m.name}"
        assert not m.name.startswith("/") and ".." not in pathlib.PurePosixPath(m.name).parts, f"rejected path: {m.name}"
        if m.name in ("program/run", "program/yarrr"):
            out = dest / pathlib.PurePosixPath(m.name).name
            out.write_bytes(tf.extractfile(m).read())
            out.chmod(0o755)
got_elf = hashlib.sha256((dest / "yarrr").read_bytes()).hexdigest()
assert got_elf == "4cf26a511a1a67579a19e52cfddca2ea8f3532cb3548ef785bfdfef2e8f372cd", f"ELF SHA mismatch: {got_elf}"
print("VERIFIED_BLOOD_A3A069A4_ELF_OK")
PY
```

### Step C — Execute Interleaved AB/BA Benchmark (`>= 5` Reps, Loopback-Only / Zero-Egress)

#### Isolation Option 1 (Preferred): Disposable Container with `--network=none`

Use any native `x86_64` Debian/Ubuntu container image containing `python3`, `openssl`, `libcrypto.so.3`, `libssl.so.3`, `libsqlite3.so.0`, and `libarchive.so.13` (and optionally `binutils` for `readelf`):

```bash
chmod -R a+rX "$WORK/repo" "$WORK/go-bin" "$WORK/blood-bin"
chmod 777 "$WORK/out"

docker run --rm \
  --network=none \
  --read-only \
  --cap-drop=ALL \
  --security-opt=no-new-privileges \
  --user 65534:65534 \
  --cpus=2 \
  --memory=1024m \
  --pids-limit=256 \
  --tmpfs /tmp:rw,nosuid,size=1024m \
  -e PYTHONDONTWRITEBYTECODE=1 \
  -e TMPDIR=/tmp \
  -v "$WORK/repo":/repo:ro \
  -v "$WORK/go-bin":/cand-a:ro \
  -v "$WORK/blood-bin":/cand-b:ro \
  -v "$WORK/out":/out:rw \
  "$BENCH_IMAGE" \
  python3 /repo/pilot/charter-blood-contract/benchmark/bench_driver_native_x64.py \
    --candidate-a /cand-a/run --label-a go-b10df51 \
    --candidate-b /cand-b/run --label-b blood-a3a069a4 \
    --verify-elf-sha-b sha256:4cf26a511a1a67579a19e52cfddca2ea8f3532cb3548ef785bfdfef2e8f372cd \
    --compile-time-a-ms "$GO_COMPILE_MS" \
    --spec-root /repo \
    --reps 5 \
    --seed 1227 \
    --workloads all \
    --require-native \
    --require-loopback-only \
    --out /out/bench_native_x64_go_vs_blood_a3a069a4.json
```

#### Isolation Option 2 (Fallback without Docker): Linux Network Namespace (`unshare --net`)

If running directly inside an isolated cloud VM without Docker, isolate networking to loopback-only using Linux user+network namespaces (requires `unshare` and `ip`):

```bash
unshare --user --map-root-user --net sh -c '
  ip link set lo up &&
  PYTHONDONTWRITEBYTECODE=1 python3 "'"$WORK"'/repo/pilot/charter-blood-contract/benchmark/bench_driver_native_x64.py" \
    --candidate-a "'"$WORK"'/go-bin/run" --label-a go-b10df51 \
    --candidate-b "'"$WORK"'/blood-bin/run" --label-b blood-a3a069a4 \
    --verify-elf-sha-b sha256:4cf26a511a1a67579a19e52cfddca2ea8f3532cb3548ef785bfdfef2e8f372cd \
    --compile-time-a-ms "'"$GO_COMPILE_MS"'" \
    --spec-root "'"$WORK"'/repo" \
    --reps 5 \
    --seed 1227 \
    --workloads all \
    --require-native \
    --require-loopback-only \
    --out "'"$WORK"'/out/bench_native_x64_go_vs_blood_a3a069a4.json"
'
```

*(If unprivileged `unshare --net` is disabled by kernel policy on the cloud sandbox, omit `--require-loopback-only`, verify firewall/egress policy separately, and record `loopback_only_netns: false` as an explicit isolation confound in the run metadata.)*

## 6. Verification & Sanitization Checklist Before Publishing Results

- Confirm `official_native_benchmark_valid == true`, `emulation_detected == false`, `reps_per_workload >= 5`, and `host_environment_and_confounds.machine == "x86_64"`.
- Confirm every compared workload has `status == "comparable"` (any failed workload stays `"not_comparable"` with `ratios_b_over_a: null` — never drop failures or cherry-pick).
- Record `go version` and Blood clean compile time (`--compile-time-b-ms`, if measured separately from clean source) in the separate artifacts metadata section.
- Scan output JSON for zero `/Users/`, `/home/`, real credentials, or private paths before committing to `pilot/charter-blood-contract/evidence/`.
- Tower read-only library shadow parity remains separately gated on Tower headroom (`5m load < 2.0` on 4 cores + stable live service) and Root approval.
