# Off-Tower Disposable Linux `x86_64` Verifier Runtime (Private Judge Side)

Prepares an off-Tower, zero-egress, read-only-binary disposable Linux `x86_64` execution runtime for judging transferred Blood `linux-x64` (`BLOOD_CPU=generic`) candidate archives against the frozen `v1` external judge oracle (`sha256:f8eb2d6f881ae5b64669f9d875a5e820f176e2c5b47f5f50cdcab445903f366d`) without touching Tower, production, or the frozen `v1` builder archive (`sha256:87e20b5b997947a27498ebc1e3850a5a25db13d0cc08ce57e745d0eb622d12e3`).

## Runtime Stack (Already Present Locally — Zero Installs, Zero Pulls)
- **Container Engine:** Running OrbStack Docker (`29.8.2`) with macOS `RosettaLinux` (`binfmt_misc` `linux/amd64` support).
- **Cached Image:** `studio-qualification-tools:0b54-node24-x64` (`sha256:1781fca0e79496e18745ea1797d1225afda2293cbb917fd88920b8ec644e2f76`, `linux/amd64`, Debian Bookworm `glibc 2.36`, Python `3.11.2`, OpenSSL `3.0.22`, SQLite `3.40.1`, `/usr/bin/ps`).
- **ISA Verification Bonus:** RosettaLinux exposes `sse4_2` with **no `avx`, no `avx2`, no `bmi2`** — stricter than Tower (`sse4_2 avx`, no `avx2`/`bmi2`) — so any accidental non-generic AVX/AVX2/BMI2 instruction in a Blood `linux-x64` binary traps immediately off-Tower.

## Hardened Isolation Controls
Every container run enforces:
- `--rm` (disposable, destroyed immediately on exit)
- `--platform=linux/amd64`
- `--network=none` (loopback `127.0.0.1` allowed; external egress blocked fail-closed)
- `--read-only` rootfs + `--tmpfs /tmp:rw,noexec,nosuid,nodev,size=512m`
- Candidate `program/`, `.spec/`, and `oracle/` mounted strictly `:ro`
- `--cap-drop=ALL --security-opt=no-new-privileges:true --user 65534:65534`
- `--cpus=1 --memory=1024m --memory-swap=1024m --pids-limit=256` + host wall-time timeout
- Cleared environment (`HOME=/tmp`, `TMPDIR=/tmp`, zero host secrets or `/Users` mount)

## Usage When Pinned Scanned Blood Candidate Archive Arrives
```bash
# 1. Verify archive SHA-256 and unpack candidate `program/` into a clean temp dir
# 2. Run pre-flight ELF check + full frozen v1 external judge (checks 01..06) inside disposable container
PYTHONDONTWRITEBYTECODE=1 python3 pilot/charter-blood-contract/verifier-runtime/run_linux_x64_verifier.py \
  --mode judge \
  --repo . \
  --candidate-program-dir /path/to/unpacked/program \
  --check all \
  --out /tmp/blood_candidate_v1_judge_report.json
```

## Explicit Boundaries & Limitations (Read Before Claiming Results)
1. **Never Claim Emulated Performance as Native:** RosettaLinux translates `x86_64` on Apple Silicon `arm64`. Use this runtime strictly for **functional `v1` conformance and `BLOOD_CPU=generic` ISA checks**. Final `WO-BLD-PERF` AB/BA comparisons MUST run both Go `b10df51` and Blood `v0.0.25` release binaries on identical native hardware.
2. **`glibc 2.36` Container Floor vs Tower `glibc 2.43`:** The cached Debian Bookworm `linux/amd64` image has `glibc 2.36` (meeting Blood's `2.27+` floor, lower than Tower's `2.43`). If a dynamically linked Blood candidate requires `GLIBC_2.38+` symbols (e.g. compiled on Ubuntu 24.04 `glibc 2.39`), pre-flight ELF inspection reports the exact `max_glibc_version` before execution; resolution is either compiling against `glibc <= 2.36` / `x86_64-unknown-linux-musl` or supplying a matching `glibc >= 2.39` `linux/amd64` image/host.
3. **Trust Boundary:** Inside Docker, the judge and candidate share one container user/namespace, and local runs lack independent verifier signing key custody (`--release off`; do not claim trusted assurance).
