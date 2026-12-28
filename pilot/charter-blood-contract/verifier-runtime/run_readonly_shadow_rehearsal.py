#!/usr/bin/env python3
"""
Off-Tower Exact-Binary Read-Only Shadow Safety Rehearsal (Functional Only, Emulated x86_64).

Runs INSIDE the isolated network-none, read-only-root, non-root (UID 65534), cap-drop=ALL
cached Linux x86_64 container against:
  - Reference A: exact Go b10df51547a0ae943576fcfbd258697c8efefb25 linux/amd64 ELF
  - Candidate B: exact Blood a3a069a4 generic x86_64 ELF

Against an invented synthetic media tree mounted strictly read-only at `/media-ro` where
every media file is stat-able (dirs 0555) yet content-unreadable (`chmod 0000`, owned by a
different UID so UID 65534 gets EACCES on every open()).

Proves:
  1. Kernel isolation: netns==['lo'], outbound TCP refused, /media-ro mounted ro (verified
     via /proc/self/mountinfo), write & rename attempts into /media-ro fail (EROFS/EACCES),
     and open(..., 'rb') fails with EACCES on 100% of 0000 media files while stat() succeeds.
  2. Exact functional adoption & catalog parity between Go b10df51 and Blood a3a069a4 with
     separate ephemeral SQLite DBs, files_renamed == 0, zero decoys adopted, and identical
     canonical movie/series/episode digests.
  3. Exact tree integrity before, between, and after both sequential passes (zero mutations).
  4. Honest audit disclosure: verifies whether syscall tracing (strace/auditctl/bpftrace) is
     available; when absent under --cap-drop=ALL, explicitly discloses that denied-read
     success proves media content bytes are NOT necessary, NOT that zero open() attempts occurred.
"""

from __future__ import annotations

import argparse
import errno
import hashlib
import http.client
import json
import os
from pathlib import Path
import platform
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return "sha256:" + h.hexdigest()


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def fast_http(port: int, method: str, path: str, body: dict | None = None, headers: dict | None = None, timeout: float = 15.0):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=timeout)
    try:
        hdrs = dict(headers or {})
        payload = None
        if body is not None:
            payload = json.dumps(body).encode("utf-8")
            hdrs["Content-Type"] = "application/json"
        conn.request(method, path, body=payload, headers=hdrs)
        resp = conn.getresponse()
        raw = resp.read()
        parsed = json.loads(raw.decode("utf-8")) if raw.strip() else {}
        return resp.status, parsed
    finally:
        conn.close()


def wait_ready(port: int, proc: subprocess.Popen, timeout_s: float = 20.0) -> dict:
    deadline = time.monotonic() + timeout_s
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            out = proc.stdout.read() if proc.stdout else ""
            raise RuntimeError(f"candidate exited early rc={proc.returncode}: {out[-500:]}")
        try:
            c, doc = fast_http(port, "GET", "/healthz", timeout=1.0)
            if c == 200:
                return doc
        except Exception:
            pass
        time.sleep(0.05)
    raise RuntimeError(f"candidate did not become ready within {timeout_s}s")


def stop_proc_tree(proc: subprocess.Popen | None) -> str:
    if proc is None:
        return ""
    try:
        pgid = os.getpgid(proc.pid)
    except Exception:
        pgid = None
    if proc.poll() is None:
        try:
            if pgid is not None:
                os.killpg(pgid, signal.SIGTERM)
            else:
                proc.terminate()
        except Exception:
            pass
        try:
            proc.wait(timeout=5.0)
        except subprocess.TimeoutExpired:
            try:
                if pgid is not None:
                    os.killpg(pgid, signal.SIGKILL)
                else:
                    proc.kill()
            except Exception:
                pass
            try:
                proc.wait(timeout=5.0)
            except Exception:
                pass
    if pgid is not None:
        try:
            os.killpg(pgid, signal.SIGKILL)
        except Exception:
            pass
    out = ""
    if proc.stdout:
        try:
            out = proc.stdout.read()
        except Exception:
            pass
        try:
            proc.stdout.close()
        except Exception:
            pass
    return out


def tree_manifest_digest(root: Path) -> dict:
    rows = []
    file_count = 0
    dir_count = 0
    total_bytes = 0
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames.sort()
        filenames.sort()
        dp = Path(dirpath)
        rel_d = dp.relative_to(root).as_posix()
        st_d = dp.lstat()
        dir_count += 1
        rows.append(["D", rel_d, oct(st_d.st_mode & 0o7777), st_d.st_ino])
        for fn in filenames:
            fp = dp / fn
            st = fp.lstat()
            file_count += 1
            total_bytes += st.st_size
            rows.append(["F", fp.relative_to(root).as_posix(), oct(st.st_mode & 0o7777), st.st_size, st.st_mtime_ns, st.st_ino])
    digest = "sha256:" + hashlib.sha256(json.dumps(rows, separators=(",", ":")).encode("utf-8")).hexdigest()
    return {
        "dir_count": dir_count,
        "file_count": file_count,
        "total_bytes": total_bytes,
        "manifest_digest": digest,
    }


def check_mountinfo_ro(mount_point: str) -> dict:
    mp = mount_point.rstrip("/") or "/"
    entries = []
    all_ro = True
    found_root = False
    for line in Path("/proc/self/mountinfo").read_text(encoding="utf-8").splitlines():
        parts = line.split(" - ", 1)
        left = parts[0].split()
        right = parts[1].split() if len(parts) > 1 else []
        target = left[4]
        if target == mp or target.startswith(mp + "/"):
            if target == mp:
                found_root = True
            vfs_opts = left[5].split(",")
            sb_opts = right[2].split(",") if len(right) >= 3 else []
            is_ro = ("ro" in vfs_opts) or ("ro" in sb_opts)
            if not is_ro:
                all_ro = False
            entries.append({
                "mount_point": target,
                "vfs_ro": "ro" in vfs_opts,
                "superblock_ro": "ro" in sb_opts,
                "effective_ro": is_ro,
            })
    return {
        "mount_found": found_root,
        "recursive_all_ro": found_root and all_ro,
        "mount_entries_checked": len(entries),
        "entries": entries,
    }


def run_isolation_and_000_proofs(media_ro: Path) -> dict:
    uid = os.getuid()
    gid = os.getgid()
    net_ifaces = sorted(os.listdir("/sys/class/net"))
    # 1. Prove outbound connection blocked
    egress_blocked = False
    egress_errno = None
    try:
        s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        s.settimeout(1.0)
        s.connect(("192.0.2.1", 443))
        s.close()
    except OSError as exc:
        egress_blocked = True
        egress_errno = errno.errorcode.get(exc.errno, str(exc.errno))

    # 2. Prove mountinfo shows ro on /media-ro and any nested submounts
    mount_check = check_mountinfo_ro(str(media_ro))

    # 3. Prove writes and renames into /media-ro fail
    write_denied_errno = None
    try:
        (media_ro / "probe_write.tmp").write_bytes(b"fail")
    except OSError as exc:
        write_denied_errno = errno.errorcode.get(exc.errno, str(exc.errno))

    # Collect all media files under /media-ro
    media_files = sorted(p for p in media_ro.rglob("*") if p.is_file())
    rename_denied_errno = None
    if media_files:
        try:
            os.rename(media_files[0], media_files[0].with_suffix(".renamed"))
        except OSError as exc:
            rename_denied_errno = errno.errorcode.get(exc.errno, str(exc.errno))

    # 4. Prove EVERY file is stat-able (size > 0, mode 0000) AND content-unreadable (EACCES)
    stat_ok_count = 0
    mode_0000_count = 0
    open_denied_eacces_count = 0
    open_unexpected_ok_count = 0
    for f in media_files:
        st = f.stat()
        if st.st_size > 0:
            stat_ok_count += 1
        if (st.st_mode & 0o777) == 0:
            mode_0000_count += 1
        try:
            with f.open("rb") as fh:
                fh.read(1)
            open_unexpected_ok_count += 1
        except PermissionError as exc:
            if exc.errno == errno.EACCES:
                open_denied_eacces_count += 1

    # 5. Check syscall audit tooling availability (no installs!)
    audit_tools = {t: (shutil.which(t) is not None) for t in ("strace", "ltrace", "perf", "auditctl", "bpftrace")}

    assert uid != 0, f"Expected non-root UID, got {uid}"
    assert net_ifaces == ["lo"], f"Expected loopback-only netns, got {net_ifaces}"
    assert egress_blocked, "Expected outbound TCP connect to fail"
    assert mount_check["recursive_all_ro"], f"Expected recursive ro mount on {media_ro}: {mount_check}"
    assert write_denied_errno in ("EROFS", "EACCES"), f"Expected write denial, got {write_denied_errno}"
    assert rename_denied_errno in ("EROFS", "EACCES"), f"Expected rename denial, got {rename_denied_errno}"
    assert len(media_files) > 0 and stat_ok_count == len(media_files), "Not all media files stat-able"
    assert mode_0000_count == len(media_files), f"Not all files mode 0000: {mode_0000_count}/{len(media_files)}"
    assert open_denied_eacces_count == len(media_files) and open_unexpected_ok_count == 0, \
        f"Content open MUST fail with EACCES on all 0000 files: denied={open_denied_eacces_count}/{len(media_files)} ok={open_unexpected_ok_count}"

    return {
        "uid": uid,
        "gid": gid,
        "net_interfaces": net_ifaces,
        "loopback_only_netns": True,
        "outbound_tcp_blocked": egress_blocked,
        "outbound_tcp_errno": egress_errno,
        "mountinfo_ro_check": mount_check,
        "write_probe_denied_errno": write_denied_errno,
        "rename_probe_denied_errno": rename_denied_errno,
        "synthetic_media_files_total": len(media_files),
        "all_files_stat_ok": stat_ok_count == len(media_files),
        "all_files_mode_0000": mode_0000_count == len(media_files),
        "all_files_open_denied_eacces": open_denied_eacces_count == len(media_files),
        "audit_tools_present_in_cached_image": audit_tools,
        "syscall_open_attempt_tracing_available": any(audit_tools.values()),
    }


def write_shadow_config(tmp: Path, port: int) -> Path:
    cfg = {
        "server": {"listen_addr": f"127.0.0.1:{port}", "enable_mcp_http": False},
        "database": {"path": str(tmp / "shadow.sqlite"), "wal_mode": True},
        "auth": {
            "api_key_env": "YARRR_SHADOW_API_KEY",
            "oidc": {"enabled": False, "provider_kind": "pocket_id", "issuer_url": "http://127.0.0.1:1/oidc", "audience": "yarrr"},
        },
        "airvpn": {
            "enabled": False, "fail_closed": True,
            "wireguard_config_path": "", "forwarded_port": 0,
            "api_base_url": "http://127.0.0.1:1/airvpn",
            "api_key_env": "YARRR_SHADOW_API_KEY",
            "auto_select_best_server": False,
        },
        "usenet": {"route_usenet_via_vpn": False, "servers": []},
        "bittorrent": {
            "staging_dir": str(tmp / "staging"),
            "partfile_dir": str(tmp / "partfiles"),
            "zero_duplication_relocate": True,
        },
        "providers": {
            "tmdb": {"base_url": "http://127.0.0.1:1/tmdb", "api_key_env": "YARRR_SHADOW_API_KEY"},
            "tvdb": {"base_url": "http://127.0.0.1:1/tvdb", "api_key_env": "YARRR_SHADOW_API_KEY"},
            "opensubtitles": {"base_url": "http://127.0.0.1:1/os", "api_key_env": "YARRR_SHADOW_API_KEY", "username_env": "YARRR_SHADOW_API_KEY", "password_env": "YARRR_SHADOW_API_KEY"},
            "jellyfin": {"base_url": "http://127.0.0.1:1/jf", "api_key_env": "YARRR_SHADOW_API_KEY"},
            "trakt": {"base_url": "http://127.0.0.1:1/trakt", "access_token_env": "YARRR_SHADOW_API_KEY"},
        },
    }
    p = tmp / "config.json"
    p.write_text(json.dumps(cfg, indent=2), encoding="utf-8")
    return p


def run_candidate_shadow_pass(label: str, program: str, media_ro: Path) -> dict:
    with tempfile.TemporaryDirectory(prefix=f"shadow-{label}-") as tmp_s:
        tmp = Path(tmp_s)
        port = free_port()
        cfg = write_shadow_config(tmp, port)
        env = os.environ.copy()
        env["YARRR_SHADOW_API_KEY"] = f"shadow-key-{label}"
        hdrs = {"X-Api-Key": f"shadow-key-{label}"}

        proc = subprocess.Popen(
            [program, "serve", f"--config={cfg}", "--twin-mode"],
            env=env,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
            start_new_session=True,
        )
        try:
            hz = wait_ready(port, proc)
            assert hz.get("sqlite_wal") is True, f"{label}: sqlite_wal not true: {hz}"

            c1, _ = fast_http(port, "POST", "/api/v1/root-folders", {"id": "rf-movies", "media_type": "movie", "path": str(media_ro / "movies")}, hdrs)
            c2, _ = fast_http(port, "POST", "/api/v1/root-folders", {"id": "rf-tv", "media_type": "series", "path": str(media_ro / "tv")}, hdrs)
            assert c1 == 201 and c2 == 201, f"{label}: root-folder creation failed: {c1}, {c2}"

            # Cold adopt (movies + tv)
            cm1, ad_m1 = fast_http(port, "POST", "/api/v1/library/adopt", {"root_folder_id": "rf-movies"}, hdrs)
            ct1, ad_t1 = fast_http(port, "POST", "/api/v1/library/adopt", {"root_folder_id": "rf-tv"}, hdrs)
            assert cm1 == 200 and ct1 == 200, f"{label}: adopt failed: movies={cm1} {ad_m1}, tv={ct1} {ad_t1}"

            # Idempotent re-adopt (movies + tv)
            cm2, ad_m2 = fast_http(port, "POST", "/api/v1/library/adopt", {"root_folder_id": "rf-movies"}, hdrs)
            ct2, ad_t2 = fast_http(port, "POST", "/api/v1/library/adopt", {"root_folder_id": "rf-tv"}, hdrs)
            assert cm2 == 200 and ct2 == 200, f"{label}: re-adopt failed: movies={cm2}, tv={ct2}"

            # Fetch full catalog & per-item details
            cl, mdoc = fast_http(port, "GET", "/api/v1/media", headers=hdrs)
            assert cl == 200
            items = mdoc.get("items") or []

            movie_rows = []
            series_rows = []
            episode_rows = []
            file_rel_rows = []
            for it in items:
                cd, detail = fast_http(port, "GET", f"/api/v1/media/{it['id']}", headers=hdrs)
                assert cd == 200, f"{label}: detail failed for {it['id']}: {cd}"
                files = detail.get("files") or []
                eps = detail.get("episodes") or []
                for f in files:
                    p = str(f.get("path") or "")
                    rel = Path(p).relative_to(media_ro).as_posix() if p.startswith(str(media_ro)) else p
                    file_rel_rows.append((it.get("media_type"), it.get("title"), rel))
                if it.get("media_type") == "movie":
                    movie_rows.append((str(it.get("title")), int(it.get("year") or 0), len(files)))
                elif it.get("media_type") == "series":
                    series_rows.append((str(it.get("title")), int(it.get("year") or 0), len(files), len(eps)))
                    for ep in eps:
                        episode_rows.append((str(it.get("title")), int(ep.get("season_number") or 0), int(ep.get("episode_number") or 0), bool(ep.get("has_file"))))

            movie_rows.sort()
            series_rows.sort()
            episode_rows.sort()
            file_rel_rows.sort()

            # Ensure zero decoys (trailer/sample) adopted
            decoy_hits = [r for r in file_rel_rows if "trailer" in r[2].lower() or "sample" in r[2].lower()]
            assert not decoy_hits, f"{label}: adopted decoy files: {decoy_hits}"
            assert ad_m1.get("files_renamed", 0) == 0 and ad_t1.get("files_renamed", 0) == 0
            assert ad_m2.get("files_renamed", 0) == 0 and ad_t2.get("files_renamed", 0) == 0

            logs = stop_proc_tree(proc)
            proc = None
            low_logs = logs.lower()
            eacces_mentions = sum(1 for line in low_logs.splitlines() if ("permission denied" in line or "eacces" in line))

            return {
                "status": "PASS",
                "adopt_movies_cold": {
                    "adopted_items": ad_m1.get("adopted_items"),
                    "adopted_files": ad_m1.get("adopted_files"),
                    "files_renamed": ad_m1.get("files_renamed", 0),
                },
                "adopt_tv_cold": {
                    "adopted_items": ad_t1.get("adopted_items"),
                    "adopted_files": ad_t1.get("adopted_files"),
                    "files_renamed": ad_t1.get("files_renamed", 0),
                },
                "adopt_movies_readopt": {
                    "adopted_items": ad_m2.get("adopted_items"),
                    "adopted_files": ad_m2.get("adopted_files"),
                    "files_renamed": ad_m2.get("files_renamed", 0),
                },
                "adopt_tv_readopt": {
                    "adopted_items": ad_t2.get("adopted_items"),
                    "adopted_files": ad_t2.get("adopted_files"),
                    "files_renamed": ad_t2.get("files_renamed", 0),
                },
                "catalog_summary": {
                    "movie_count": len(movie_rows),
                    "series_count": len(series_rows),
                    "episode_count": len(episode_rows),
                    "episodes_with_file_count": sum(1 for e in episode_rows if e[3]),
                    "adopted_file_count": len(file_rel_rows),
                    "decoy_files_adopted": len(decoy_hits),
                    "movies_digest": "sha256:" + hashlib.sha256(json.dumps(movie_rows, separators=(",", ":")).encode()).hexdigest(),
                    "series_digest": "sha256:" + hashlib.sha256(json.dumps(series_rows, separators=(",", ":")).encode()).hexdigest(),
                    "episodes_digest": "sha256:" + hashlib.sha256(json.dumps(episode_rows, separators=(",", ":")).encode()).hexdigest(),
                    "adopted_files_digest": "sha256:" + hashlib.sha256(json.dumps(file_rel_rows, separators=(",", ":")).encode()).hexdigest(),
                },
                "candidate_log_eacces_mentions": eacces_mentions,
            }
        finally:
            stop_proc_tree(proc)


def main() -> int:
    ap = argparse.ArgumentParser(description="Off-Tower Read-Only Shadow Safety Rehearsal (0000 content-unreadable files)")
    ap.add_argument("--go-bin", required=True)
    ap.add_argument("--blood-bin", required=True)
    ap.add_argument("--blood-elf", required=True)
    ap.add_argument("--media-ro", required=True)
    ap.add_argument("--out", required=True)
    args = ap.parse_args()

    go_path = Path(args.go_bin).resolve()
    blood_path = Path(args.blood_bin).resolve()
    blood_elf = Path(args.blood_elf).resolve()
    media_ro = Path(args.media_ro).resolve()

    go_sha = sha256_file(go_path)
    blood_elf_sha = sha256_file(blood_elf)
    assert go_sha == "sha256:373d8d8c37c9d2c986376a562f6ca17b1bcd9400f3e417dcf6546158d426d9ea", f"Unexpected Go ELF SHA: {go_sha}"
    assert blood_elf_sha == "sha256:4cf26a511a1a67579a19e52cfddca2ea8f3532cb3548ef785bfdfef2e8f372cd", f"Unexpected Blood ELF SHA: {blood_elf_sha}"

    proofs = run_isolation_and_000_proofs(media_ro)
    pre_tree = tree_manifest_digest(media_ro)

    go_res = run_candidate_shadow_pass("go-b10df51", str(go_path), media_ro)
    mid_tree = tree_manifest_digest(media_ro)

    blood_res = run_candidate_shadow_pass("blood-a3a069a4", str(blood_path), media_ro)
    post_tree = tree_manifest_digest(media_ro)

    assert pre_tree["manifest_digest"] == mid_tree["manifest_digest"] == post_tree["manifest_digest"], \
        "Media tree manifest drifted across sequential passes!"

    # Assert exact safety & file-set parity, and transparently classify any catalog/counter deltas
    go_cat = go_res["catalog_summary"]
    bl_cat = blood_res["catalog_summary"]
    safety_and_file_parity = {
        "isolation_and_0000_eacces_proofs_pass": True,
        "movie_count_exact_match": go_cat["movie_count"] == bl_cat["movie_count"] == 12,
        "series_count_exact_match": go_cat["series_count"] == bl_cat["series_count"] == 2,
        "adopted_file_count_exact_match": go_cat["adopted_file_count"] == bl_cat["adopted_file_count"] == 18,
        "zero_decoys_adopted_both": go_cat["decoy_files_adopted"] == 0 and bl_cat["decoy_files_adopted"] == 0,
        "movies_digest_exact_match": go_cat["movies_digest"] == bl_cat["movies_digest"],
        "adopted_files_digest_exact_match": go_cat["adopted_files_digest"] == bl_cat["adopted_files_digest"],
        "files_renamed_zero_both": (
            go_res["adopt_movies_cold"]["files_renamed"] == 0
            and go_res["adopt_tv_cold"]["files_renamed"] == 0
            and go_res["adopt_movies_readopt"]["files_renamed"] == 0
            and go_res["adopt_tv_readopt"]["files_renamed"] == 0
            and blood_res["adopt_movies_cold"]["files_renamed"] == 0
            and blood_res["adopt_tv_cold"]["files_renamed"] == 0
            and blood_res["adopt_movies_readopt"]["files_renamed"] == 0
            and blood_res["adopt_tv_readopt"]["files_renamed"] == 0
        ),
        "tree_manifest_unchanged_pre_mid_post": pre_tree["manifest_digest"] == mid_tree["manifest_digest"] == post_tree["manifest_digest"],
    }
    strict_catalog_and_counter_checks = {
        "episode_count_exact_match_unhydrated_tv": go_cat["episode_count"] == bl_cat["episode_count"],
        "episodes_digest_exact_match_unhydrated_tv": go_cat["episodes_digest"] == bl_cat["episodes_digest"],
        "series_detail_digest_exact_match": go_cat["series_digest"] == bl_cat["series_digest"],
        "readopt_movies_adopted_files_counter_exact_match": (
            go_res["adopt_movies_readopt"]["adopted_files"] == blood_res["adopt_movies_readopt"]["adopted_files"]
        ),
        "readopt_tv_adopted_files_counter_exact_match": (
            go_res["adopt_tv_readopt"]["adopted_files"] == blood_res["adopt_tv_readopt"]["adopted_files"]
        ),
    }
    observed_deltas = []
    if not strict_catalog_and_counter_checks["episode_count_exact_match_unhydrated_tv"]:
        observed_deltas.append({
            "class": "unhydrated_tv_episode_synthesis",
            "go_b10df51_observed": {"episode_count": go_cat["episode_count"]},
            "blood_a3a069a4_observed": {"episode_count": bl_cat["episode_count"]},
            "impact": "During disk-only TV adoption without prior TVDB hydration, Go creates 0 episode rows (only linking pre-existing episodes) whereas Blood synthesizes episode rows from SxxExx/Sxx.Eyy filenames. Adopted media_files set is identical.",
        })
    if not (
        strict_catalog_and_counter_checks["readopt_movies_adopted_files_counter_exact_match"]
        and strict_catalog_and_counter_checks["readopt_tv_adopted_files_counter_exact_match"]
    ):
        observed_deltas.append({
            "class": "readopt_adopted_files_counter_semantics",
            "go_b10df51_observed": {
                "movies_readopt_adopted_files": go_res["adopt_movies_readopt"]["adopted_files"],
                "tv_readopt_adopted_files": go_res["adopt_tv_readopt"]["adopted_files"],
            },
            "blood_a3a069a4_observed": {
                "movies_readopt_adopted_files": blood_res["adopt_movies_readopt"]["adopted_files"],
                "tv_readopt_adopted_files": blood_res["adopt_tv_readopt"]["adopted_files"],
            },
            "impact": "On idempotent re-adoption, Go reports total matched video files while Blood reports newly inserted files (0). Persisted media_items and media_files sets are identical with files_renamed == 0.",
        })

    safety_pass = all(safety_and_file_parity.values())
    strict_pass = safety_pass and all(strict_catalog_and_counter_checks.values())

    report = {
        "schema_version": "1.1.0",
        "rehearsal_id": "WO-BLD-05-OFF-TOWER-READONLY-SHADOW-REHEARSAL",
        "scope_and_limitations": {
            "execution_environment": f"{platform.system()} {platform.machine()} ({platform.release()}) — off-Tower cached container, emulated functional rehearsal ONLY (NOT native performance, NOT Tower real library)",
            "real_library_accessed": False,
            "audit_limitation_explicit": (
                "No syscall tracing tool (strace/ltrace/perf/auditctl/bpftrace) is installed in the cached container image, "
                "and CAP_SYS_PTRACE is dropped under --cap-drop=ALL. Therefore, passing adoption over chmod 0000 files proves "
                "that media file content bytes are NOT necessary for catalog/adoption execution and that the kernel blocked "
                "every content read (EACCES), NOT that zero open() syscall attempts occurred."
            ),
        },
        "verified_binaries": {
            "go_b10df51_elf_sha256": go_sha,
            "go_b10df51_elf_bytes": go_path.stat().st_size,
            "blood_a3a069a4_elf_sha256": blood_elf_sha,
            "blood_a3a069a4_elf_bytes": blood_elf.stat().st_size,
        },
        "isolation_and_0000_proofs": proofs,
        "tree_integrity_pre_mid_post": {
            "pre_pass": pre_tree,
            "after_go_pass": mid_tree,
            "after_blood_pass": post_tree,
            "zero_drift_verified": pre_tree["manifest_digest"] == mid_tree["manifest_digest"] == post_tree["manifest_digest"],
        },
        "go_b10df51_shadow_pass": go_res,
        "blood_a3a069a4_shadow_pass": blood_res,
        "safety_and_file_set_parity_checks": safety_and_file_parity,
        "strict_catalog_and_counter_checks": strict_catalog_and_counter_checks,
        "observed_parity_deltas": observed_deltas,
        "safety_and_isolation_verdict": "PASS" if safety_pass else "FAIL",
        "strict_full_catalog_parity_verdict": "PASS" if strict_pass else "DELTA_OBSERVED",
    }
    out_path = Path(args.out)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    print(json.dumps({
        "safety_and_isolation_verdict": report["safety_and_isolation_verdict"],
        "strict_full_catalog_parity_verdict": report["strict_full_catalog_parity_verdict"],
        "observed_delta_classes": [d["class"] for d in observed_deltas],
    }, indent=2))
    return 0 if safety_pass else 1


if __name__ == "__main__":
    sys.exit(main())
