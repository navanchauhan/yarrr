#!/usr/bin/env python3
"""
Hardened Off-Tower Disposable Linux x86_64 Verifier Runtime (Private Judge Side).

Runs a Linux x86_64 candidate `program/run` binary against Yarrr's frozen v1 external
black-box judge (`pilot/charter-blood-contract/oracle/`) inside an already-cached,
strictly disposable Docker/RosettaLinux container with:
  - `--platform=linux/amd64` (RosettaLinux emulation; functional verification ONLY, NEVER native perf!)
  - `--network=none` (loopback 127.0.0.1 only; zero external egress)
  - `--read-only` rootfs + read-only mounts for candidate `program/`, `.spec/`, and `oracle/`
  - Ephemeral writable `/tmp` tmpfs (`rw,noexec,nosuid,nodev`)
  - `--cap-drop=ALL --security-opt=no-new-privileges:true --user 65534:65534`
  - Bounded CPU (`--cpus=1`), RAM (`--memory=1024m --memory-swap=1024m`), PIDs (`--pids-limit=256`),
    and hard host-side wall-time timeout
  - Cleared environment (zero host secrets/tokens/SSH keys)

Does NOT modify frozen v1 contracts, v1 oracle, v1 order, or v1 builder archive.
Does NOT install host packages, pull images, or touch Tower/production.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import struct
import subprocess
import sys
import tempfile
import time

DEFAULT_IMAGE = "studio-qualification-tools:0b54-node24-x64"
DEFAULT_IMAGE_ID = "sha256:1781fca0e79496e18745ea1797d1225afda2293cbb917fd88920b8ec644e2f76"
CONTAINER_PATH = "/opt/qualification-python/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
V1_CHECKS = [
    "check_01_interface_auth_mcp_cli",
    "check_02_catalog_naming_profiles_adv",
    "check_03_usenet_unpack_failover_adv",
    "check_04_bt_airvpn_recycle_subtitles_sync",
    "check_05_crash_recovery_adv22_adv23",
    "check_06_storage_wal_fk_clock_rollback",
]
V2_CHECKS = [*V1_CHECKS, "check_07_v2_cli_envelopes_hydration_lease"]


def inspect_elf_x64(path: Path) -> dict:
    """Pure-Python ELF64 x86_64 header + GLIBC symbol-version pre-flight probe."""
    raw = path.read_bytes()
    if len(raw) < 64 or raw[:4] != b"\x7fELF":
        return {"is_elf": False, "error": "not an ELF binary"}
    ei_class = raw[4]  # 2 == ELF64
    ei_data = raw[5]   # 1 == little-endian
    e_type, e_machine = struct.unpack("<HH", raw[16:20]) if ei_data == 1 else (0, 0)
    glibc_vers = sorted(set(m.decode("ascii") for m in re.findall(rb"GLIBC_\d+\.\d+(?:\.\d+)?", raw)))
    openssl_vers = sorted(set(m.decode("ascii") for m in re.findall(rb"OPENSSL_\d+\.\d+(?:\.\d+)?", raw)))
    interp_matches = re.findall(rb"/lib(?:64)?/ld-[^\x00]{1,64}", raw)
    return {
        "is_elf": True,
        "elf_class": "ELF64" if ei_class == 2 else f"class_{ei_class}",
        "is_x86_64": e_machine == 62,
        "e_machine": e_machine,
        "e_type": "ET_EXEC" if e_type == 2 else ("ET_DYN" if e_type == 3 else f"type_{e_type}"),
        "size_bytes": len(raw),
        "sha256": "sha256:" + hashlib.sha256(raw).hexdigest(),
        "interpreters_referenced": [m.decode("ascii", "replace") for m in sorted(set(interp_matches))],
        "glibc_versions_referenced": glibc_vers,
        "max_glibc_version": max(glibc_vers, key=lambda s: [int(x) for x in s.split("_")[1].split(".")]) if glibc_vers else None,
        "openssl_versions_referenced": openssl_vers,
        "static_or_no_glibc_symvers": len(glibc_vers) == 0,
    }


def docker_base_cmd(
    image: str,
    mounts: list[tuple[Path, str, str]],
    cpus: str = "1",
    memory: str = "1024m",
    pids_limit: int = 256,
    tmpfs_size: str = "512m",
) -> list[str]:
    cmd = [
        "docker", "run", "--rm",
        "--platform=linux/amd64",
        "--network=none",
        "--read-only",
        f"--tmpfs", f"/tmp:rw,noexec,nosuid,nodev,size={tmpfs_size}",
        "--cap-drop=ALL",
        "--security-opt=no-new-privileges:true",
        "--user", "65534:65534",
        f"--cpus={cpus}",
        f"--memory={memory}",
        f"--memory-swap={memory}",
        f"--pids-limit={pids_limit}",
        "-e", "HOME=/tmp",
        "-e", "TMPDIR=/tmp",
        "-e", "PYTHONDONTWRITEBYTECODE=1",
        "-e", f"PATH={CONTAINER_PATH}",
        "-w", "/tmp",
    ]
    for host_p, cont_p, mode in mounts:
        cmd.extend(["-v", f"{host_p.resolve()}:{cont_p}:{mode}"])
    cmd.append(image)
    return cmd


def check_image_cached(image: str) -> dict:
    proc = subprocess.run(
        ["docker", "image", "inspect", "--format", "{{.Id}}|{{.Os}}/{{.Architecture}}", image],
        capture_output=True, text=True, check=False,
    )
    if proc.returncode != 0:
        raise RuntimeError(f"Required cached Docker image not found locally (no pull permitted): {image}: {proc.stderr.strip()}")
    img_id, plat = proc.stdout.strip().split("|", 1)
    return {"image": image, "image_id": img_id, "platform": plat}


def run_smoke(repo: Path, image: str, out_path: Path) -> dict:
    """
    Lightweight off-Tower Linux x86_64 verifier readiness test:
      1. Builds a tiny synthetic benign Linux x86_64 ELF HTTP/CLI fixture in ephemeral /tmp.
      2. Verifies inside hardened disposable container:
         - x86_64 arch, glibc 2.36, no avx2/bmi2 (enforces BLOOD_CPU=generic compatibility)
         - read-only mounts (/candidate, /oracle, /spec) and read-only rootfs reject writes
         - ephemeral /tmp writable & noexec enforced
         - zero host secrets/home visible
         - loopback 127.0.0.1 HTTP works against benign Linux x86_64 ELF
         - external egress (1.1.1.1:443) blocked fail-closed under --network=none
         - wall-time timeout kills runaway process cleanly
      3. Runs ONE fast real v1 judge check (`check_06_storage_wal_fk_clock_rollback`, ~3s)
         inside the identical hardened container against a disposable cross-compiled
         Linux x86_64 Go b10df51 binary to prove end-to-end v1 oracle + container readiness.
    """
    img_meta = check_image_cached(image)
    oracle_dir = repo / "pilot/charter-blood-contract/oracle"
    spec_dir = repo / ".spec"

    with tempfile.TemporaryDirectory(prefix="yarrr-x64-verifier-smoke-") as tmp_s:
        tmp = Path(tmp_s)
        # 1. Compile tiny synthetic benign Linux x86_64 ELF fixture (NOT Yarrr source)
        benign_src = tmp / "benign_main.go"
        benign_src.write_text(
            'package main\n'
            'import ("encoding/json"; "flag"; "fmt"; "net/http"; "os"; "time")\n'
            'func main() {\n'
            '  if len(os.Args) > 1 && os.Args[1] == "version" { fmt.Println("benign-x64-fixture 1.0.0"); return }\n'
            '  if len(os.Args) > 1 && os.Args[1] == "sleep" { time.Sleep(30 * time.Second); return }\n'
            '  fs := flag.NewFlagSet("serve", flag.ExitOnError)\n'
            '  addr := fs.String("addr", "127.0.0.1:18999", "addr")\n'
            '  _ = fs.Parse(os.Args[2:])\n'
            '  mux := http.NewServeMux()\n'
            '  mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {\n'
            '    w.Header().Set("Content-Type", "application/json")\n'
            '    _ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "fixture": "benign-linux-x64"})\n'
            '  })\n'
            '  _ = http.ListenAndServe(*addr, mux)\n'
            '}\n',
            encoding="utf-8",
        )
        benign_dir = tmp / "benign_program"
        benign_dir.mkdir()
        benign_bin = benign_dir / "run"
        env_x64 = {**os.environ, "CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": "amd64"}
        subprocess.run(
            ["go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w", "-o", str(benign_bin), str(benign_src)],
            env=env_x64, check=True,
        )
        benign_bin.chmod(0o555)
        benign_elf = inspect_elf_x64(benign_bin)
        assert benign_elf["is_elf"] and benign_elf["is_x86_64"], f"Benign fixture not Linux x86_64 ELF: {benign_elf}"

        # 2. Run container isolation + loopback + no-egress + RO-mount + benign ELF probe
        probe_py = """
import json, os, pathlib, socket, subprocess, sys, time, urllib.request

res = {}
res["uname_m"] = os.uname().machine
res["uid"] = os.getuid()
res["gid"] = os.getgid()
cpuinfo = pathlib.Path("/proc/cpuinfo").read_text(errors="ignore")
flags_line = next((l for l in cpuinfo.splitlines() if l.startswith("flags")), "")
flags = set(flags_line.split(":", 1)[1].split()) if ":" in flags_line else set()
res["cpu_has_sse4_2"] = "sse4_2" in flags
res["cpu_has_avx"] = "avx" in flags
res["cpu_has_avx2"] = "avx2" in flags
res["cpu_has_bmi2"] = "bmi2" in flags
res["enforces_generic_no_avx2_bmi2"] = (not res["cpu_has_avx2"]) and (not res["cpu_has_bmi2"])
res["glibc"] = subprocess.check_output(["ldd", "--version"], text=True).splitlines()[0]
res["python_version"] = sys.version.split()[0]
res["openssl_version"] = subprocess.check_output(["openssl", "version"], text=True).strip()

# Check cgroup memory & pid limits visible inside container
for k, p in [("cgroup_mem_max", "/sys/fs/cgroup/memory.max"), ("cgroup_pids_max", "/sys/fs/cgroup/pids.max"), ("cgroup_cpu_max", "/sys/fs/cgroup/cpu.max")]:
    pp = pathlib.Path(p)
    res[k] = pp.read_text().strip() if pp.exists() else None

# Verify read-only mounts and rootfs refuse writes
ro_blocked = {}
for label, target in [
    ("candidate_binary_ro", "/candidate/program/tamper"),
    ("oracle_ro", "/oracle/tamper"),
    ("spec_ro", "/spec/tamper"),
    ("rootfs_ro", "/etc/tamper"),
]:
    try:
        pathlib.Path(target).write_text("x")
        ro_blocked[label] = False
    except OSError:
        ro_blocked[label] = True
res["readonly_enforced"] = ro_blocked

# Verify /tmp is writable and noexec enforced
p_tmp = pathlib.Path("/tmp/ephemeral_test.txt")
p_tmp.write_text("ok")
res["ephemeral_tmp_writable"] = p_tmp.read_text() == "ok"
sh_tmp = pathlib.Path("/tmp/try_exec.sh")
sh_tmp.write_text("#!/bin/sh\\necho bad\\n")
sh_tmp.chmod(0o755)
try:
    subprocess.run([str(sh_tmp)], check=True)
    res["tmp_noexec_enforced"] = False
except OSError:
    res["tmp_noexec_enforced"] = True

# Verify zero host secrets / home leakage
res["host_users_visible"] = pathlib.Path("/Users").exists()
res["sensitive_env_vars"] = [k for k in os.environ if any(tok in k.upper() for tok in ("KEY", "SECRET", "TOKEN", "PASS", "AWS", "GITHUB", "SSH"))]

# Verify external network egress is blocked (--network=none)
egress_blocked = False
try:
    s = socket.create_connection(("1.1.1.1", 443), timeout=1.5)
    s.close()
except OSError as exc:
    egress_blocked = True
    res["egress_error_errno"] = exc.errno
res["external_egress_blocked"] = egress_blocked

# Verify benign Linux x86_64 ELF CLI + loopback TCP 127.0.0.1 HTTP works
ver_out = subprocess.check_output(["/candidate/program/run", "version"], text=True).strip()
res["benign_elf_version"] = ver_out
s = socket.socket()
s.bind(("127.0.0.1", 0))
port = s.getsockname()[1]
s.close()
proc = subprocess.Popen(["/candidate/program/run", "serve", f"--addr=127.0.0.1:{port}"])
try:
    ok = False
    for _ in range(50):
        try:
            with urllib.request.urlopen(f"http://127.0.0.1:{port}/healthz", timeout=1.0) as r:
                body = json.loads(r.read().decode())
                if r.status == 200 and body.get("ok") is True:
                    ok = True
                    res["benign_elf_loopback_body"] = body
                    break
        except Exception:
            time.sleep(0.05)
    res["loopback_tcp_works"] = ok
finally:
    proc.terminate()
    proc.wait(timeout=5)

print(json.dumps(res, indent=2))
"""
        cmd_probe = docker_base_cmd(
            image,
            mounts=[(benign_dir, "/candidate/program", "ro"), (oracle_dir, "/oracle", "ro"), (spec_dir, "/spec/.spec", "ro")],
            cpus="1", memory="512m", pids_limit=128, tmpfs_size="256m",
        ) + ["python3", "-c", probe_py]
        p_probe = subprocess.run(cmd_probe, capture_output=True, text=True, timeout=30, check=True)
        probe_res = json.loads(p_probe.stdout)
        assert probe_res["uname_m"] == "x86_64"
        assert probe_res["enforces_generic_no_avx2_bmi2"] is True
        assert all(probe_res["readonly_enforced"].values())
        assert probe_res["ephemeral_tmp_writable"] is True
        assert probe_res["tmp_noexec_enforced"] is True
        assert probe_res["host_users_visible"] is False
        assert probe_res["sensitive_env_vars"] == []
        assert probe_res["external_egress_blocked"] is True
        assert probe_res["loopback_tcp_works"] is True

        # 3. Verify hard wall-time timeout enforcement against benign sleep fixture
        cmd_to = docker_base_cmd(
            image,
            mounts=[(benign_dir, "/candidate/program", "ro")],
            cpus="1", memory="256m", pids_limit=64, tmpfs_size="64m",
        ) + ["/candidate/program/run", "sleep"]
        timeout_enforced = False
        t0 = time.perf_counter()
        try:
            subprocess.run(cmd_to, capture_output=True, text=True, timeout=2.0, check=False)
        except subprocess.TimeoutExpired:
            timeout_enforced = True
        timeout_elapsed_s = round(time.perf_counter() - t0, 2)
        assert timeout_enforced, "Wall-time timeout was not enforced!"

        # 4. End-to-end v1 judge check_06 smoke inside the exact hardened Linux x86_64 container
        #    using a disposable cross-compiled Linux x86_64 Go b10df51 binary (deleted on exit)
        go_x64_dir = tmp / "go_b10df51_x64_program"
        go_x64_dir.mkdir()
        go_x64_bin = go_x64_dir / "run"
        subprocess.run(
            ["go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w", "-o", str(go_x64_bin), "./cmd/yarrr"],
            cwd=repo, env=env_x64, check=True,
        )
        go_x64_bin.chmod(0o555)
        go_x64_elf = inspect_elf_x64(go_x64_bin)

        t_j0 = time.perf_counter()
        cmd_j06 = docker_base_cmd(
            image,
            mounts=[(go_x64_dir, "/candidate/program", "ro"), (oracle_dir, "/oracle", "ro"), (spec_dir, "/spec/.spec", "ro")],
            cpus="1", memory="1024m", pids_limit=256, tmpfs_size="512m",
        ) + ["python3", "/oracle/check_storage_wal.py", "--program", "/candidate/program/run", "--spec-root", "/spec"]
        p_j06 = subprocess.run(cmd_j06, capture_output=True, text=True, timeout=60, check=False)
        j06_elapsed_s = round(time.perf_counter() - t_j0, 2)
        assert p_j06.returncode == 0, f"v1 check_06 inside Linux x86_64 container failed: {p_j06.stdout} {p_j06.stderr}"
        j06_out = json.loads(p_j06.stdout)

        report = {
            "schema_version": "1.0.0",
            "purpose": "Off-Tower disposable Linux x86_64 verifier readiness verification (private judge side; zero candidate fetched; frozen v1 untouched)",
            "readiness_status": "READY_WITH_DOCUMENTED_BOUNDARIES",
            "emulation_disclaimer": "RosettaLinux on Apple Silicon arm64 emulates x86_64 for functional conformance and generic ISA verification ONLY. NEVER claim emulated results as native performance; final AB/BA comparison requires identical native hardware.",
            "container_runtime": {
                "engine": "OrbStack Docker (already running; zero installs, zero host config edits, zero image pulls)",
                **img_meta,
                "hardening_flags": [
                    "--rm", "--platform=linux/amd64", "--network=none", "--read-only",
                    "--tmpfs /tmp:rw,noexec,nosuid,nodev", "--cap-drop=ALL",
                    "--security-opt=no-new-privileges:true", "--user 65534:65534",
                    "--cpus=1", "--memory=1024m", "--memory-swap=1024m", "--pids-limit=256",
                ],
            },
            "benign_linux_x64_fixture_elf": {k: v for k, v in benign_elf.items() if k != "sha256"},
            "isolation_and_isa_probe": probe_res,
            "wall_time_timeout_control": {"enforced": timeout_enforced, "elapsed_s": timeout_elapsed_s},
            "v1_judge_check_06_linux_x64_smoke": {
                "reference_baseline_commit": "b10df51547a0ae943576fcfbd258697c8efefb25",
                "cross_compiled_elf": {
                    "elf_class": go_x64_elf["elf_class"],
                    "is_x86_64": go_x64_elf["is_x86_64"],
                    "size_bytes": go_x64_elf["size_bytes"],
                    "static_or_no_glibc_symvers": go_x64_elf["static_or_no_glibc_symvers"],
                },
                "returncode": p_j06.returncode,
                "elapsed_s": j06_elapsed_s,
                "result": j06_out,
            },
            "documented_boundaries_and_caveats": [
                "EMULATION_NOT_NATIVE_PERF: RosettaLinux x86_64 emulation on arm64 Mac validates functional parity and BLOOD_CPU=generic ISA compatibility, NOT native performance.",
                "GLIBC_2_36_CONTAINER_FLOOR: Cached Debian Bookworm x64 image ships glibc 2.36 (Tower has glibc 2.43; Blood v0.0.25 floor is glibc 2.27+). A Blood candidate dynamically linked against glibc > 2.36 (e.g. Ubuntu 24.04 glibc 2.39) will be flagged immediately by pre-flight ELF inspection and will require either a glibc<=2.36/musl build or a glibc>=2.39 x64 container/host.",
                "SHARED_CONTAINER_NAMESPACE_AND_SIGNER_CUSTODY: Within a single Docker container, the Python judge and candidate share container UID/namespace (unlike Charter --isolation vm), and local runs lack independent verifier signing custody; receipts stay unsigned and release remains off.",
            ],
        }
        out_path.parent.mkdir(parents=True, exist_ok=True)
        out_path.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
        print(json.dumps({"status": "PASS", "readiness": report["readiness_status"], "out": str(out_path), "check_06_elapsed_s": j06_elapsed_s}, indent=2))
        return report


def run_judge(
    repo: Path,
    image: str,
    candidate_program_dir: Path,
    check: str,
    cpus: str,
    memory: str,
    timeout_s: int,
    out_path: Path,
    allow_stub: bool = False,
    provenance_note: str = "",
    spec_version: str = "v1",
) -> int:
    img_meta = check_image_cached(image)
    prog = candidate_program_dir / "run"
    if not prog.is_file():
        raise FileNotFoundError(f"Candidate executable missing: {prog}")
    elf_target = prog
    elf_info = inspect_elf_x64(prog)
    wrapper_info = None
    if not elf_info.get("is_elf"):
        alt = candidate_program_dir / "yarrr"
        if alt.is_file():
            alt_info = inspect_elf_x64(alt)
            if alt_info.get("is_elf") and alt_info.get("is_x86_64"):
                wrapper_info = {
                    "entrypoint": "program/run",
                    "sha256": "sha256:" + hashlib.sha256(prog.read_bytes()).hexdigest(),
                    "size_bytes": prog.stat().st_size,
                    "target_elf": "program/yarrr",
                }
                elf_target = alt
                elf_info = alt_info
    if (not allow_stub) and (not elf_info.get("is_elf") or not elf_info.get("is_x86_64")):
        raise RuntimeError(f"Candidate is not a Linux x86_64 ELF binary: {elf_info}")

    # Offline ldd probe inside the exact --network=none judge container
    ldd_output = None
    if elf_info.get("is_elf"):
        cont_elf = "/candidate/program/" + elf_target.name
        ldd_cmd = docker_base_cmd(
            image,
            mounts=[(candidate_program_dir, "/candidate/program", "ro")],
            cpus="1", memory="256m", pids_limit=64, tmpfs_size="64m",
        ) + ["ldd", cont_elf]
        ldd_proc = subprocess.run(ldd_cmd, capture_output=True, text=True, timeout=20, check=False)
        ldd_output = {
            "returncode": ldd_proc.returncode,
            "lines": [ln.strip() for ln in ldd_proc.stdout.splitlines() if ln.strip()],
            "stderr": ldd_proc.stderr.strip(),
        }

    oracle_dir = repo / "pilot/charter-blood-contract/oracle"
    spec_dir = repo / ".spec"
    v2_spec_overlay = repo / "pilot/charter-blood-contract/spec-overlay-v2/.spec"
    default_checks = V2_CHECKS if spec_version == "v2" else V1_CHECKS
    to_run = default_checks if check == "all" else [check]
    staged_spec_tmp = None
    try:
        if spec_version == "v2":
            staged_spec_tmp = Path(tempfile.mkdtemp(prefix="yarrr-v2-spec-ro-"))
            shutil.copytree(spec_dir, staged_spec_tmp / ".spec")
            for p in sorted((repo / "pilot/charter-blood-contract/spec-overlay/.spec").rglob("*")):
                if p.is_file():
                    dst = staged_spec_tmp / ".spec" / p.relative_to(repo / "pilot/charter-blood-contract/spec-overlay/.spec")
                    dst.parent.mkdir(parents=True, exist_ok=True)
                    shutil.copy2(p, dst)
            for p in sorted(v2_spec_overlay.rglob("*")):
                if p.is_file():
                    dst = staged_spec_tmp / ".spec" / p.relative_to(v2_spec_overlay)
                    dst.parent.mkdir(parents=True, exist_ok=True)
                    shutil.copy2(p, dst)
            mount_spec_dir = staged_spec_tmp / ".spec"
        else:
            mount_spec_dir = spec_dir

        results = {}
        all_ok = True
        for chk in to_run:
            if chk == "check_06_storage_wal_fk_clock_rollback":
                inner_argv = ["python3", "/oracle/check_storage_wal.py", "--program", "/candidate/program/run", "--spec-root", "/spec"]
            elif chk == "check_07_v2_cli_envelopes_hydration_lease":
                inner_argv = ["python3", "/oracle/check_v2_contract_clarifications.py", "--program", "/candidate/program/run", "--spec-root", "/spec"]
            else:
                inner_argv = ["python3", "/oracle/judge.py", "--program", "/candidate/program/run", "--spec-root", "/spec", "--check", chk]
            cmd = docker_base_cmd(
                image,
                mounts=[(candidate_program_dir, "/candidate/program", "ro"), (oracle_dir, "/oracle", "ro"), (mount_spec_dir, "/spec/.spec", "ro")],
                cpus=cpus, memory=memory, pids_limit=256, tmpfs_size="512m",
            ) + inner_argv
            t0 = time.perf_counter()
            try:
                proc = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout_s, check=False)
                elapsed_s = round(time.perf_counter() - t0, 2)
                ok = proc.returncode == 0
                results[chk] = {
                    "status": "passed" if ok else "failed",
                    "returncode": proc.returncode,
                    "elapsed_s": elapsed_s,
                    "stdout_tail": proc.stdout.strip()[-1200:],
                    "stderr_tail": proc.stderr.strip()[-1200:],
                }
                if not ok:
                    all_ok = False
            except subprocess.TimeoutExpired:
                all_ok = False
                results[chk] = {"status": "timed_out", "timeout_s": timeout_s}
    finally:
        if staged_spec_tmp is not None:
            shutil.rmtree(staged_spec_tmp, ignore_errors=True)

    report = {
        "schema_version": "1.0.0",
        "mode": "linux_x64_disposable_container_judge",
        "emulation_disclaimer": "RosettaLinux x86_64 emulation — functional verification ONLY, not native performance.",
        "provenance_note": provenance_note or None,
        "container_image": img_meta,
        "entrypoint_wrapper": wrapper_info,
        "candidate_elf": elf_info,
        "offline_ldd_probe": ldd_output,
        "overall_status": "PASS" if all_ok else "FAIL",
        "checks": results,
    }
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    print(json.dumps({"overall_status": report["overall_status"], "checks": {k: v["status"] for k, v in results.items()}, "out": str(out_path)}, indent=2))
    return 0 if all_ok else 1


def main() -> int:
    ap = argparse.ArgumentParser(description="Off-Tower disposable Linux x86_64 verifier runtime")
    ap.add_argument("--mode", choices=["smoke", "judge"], required=True)
    ap.add_argument("--repo", default=".")
    ap.add_argument("--image", default=DEFAULT_IMAGE)
    ap.add_argument("--candidate-program-dir", default="")
    ap.add_argument("--check", default="all", choices=["all", *V2_CHECKS])
    ap.add_argument("--spec-version", default="v1", choices=["v1", "v2"])
    ap.add_argument("--cpus", default="1")
    ap.add_argument("--memory", default="1024m")
    ap.add_argument("--timeout-s", type=int, default=300)
    ap.add_argument("--allow-stub", action="store_true")
    ap.add_argument("--provenance-note", default="")
    ap.add_argument("--out", required=True)
    args = ap.parse_args()

    repo = Path(args.repo).resolve()
    out_path = Path(args.out).resolve()
    if args.mode == "smoke":
        run_smoke(repo, args.image, out_path)
        return 0
    return run_judge(
        repo,
        args.image,
        Path(args.candidate_program_dir).resolve(),
        args.check,
        args.cpus,
        args.memory,
        args.timeout_s,
        out_path,
        allow_stub=args.allow_stub,
        provenance_note=args.provenance_note,
        spec_version=args.spec_version,
    )


if __name__ == "__main__":
    sys.exit(main())
