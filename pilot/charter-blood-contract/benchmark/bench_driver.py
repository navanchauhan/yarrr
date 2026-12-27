#!/usr/bin/env python3
"""
External Black-Box Comparative Benchmark Driver for Yarrr Go vs Blood (WO-BLD-PERF).

Supports:
  - Single-candidate baseline establishment (`--candidate-a`)
  - Interleaved randomized balanced AB/BA paired comparison (`--candidate-a` + `--candidate-b`, `--reps >= 5`)
  - Separate build/binary size & compile-time measurement (`--build-cmd-a` / `--build-cmd-b`)
  - All 7 offline synthetic workloads (W1..W7) with strict correctness & canonical digest gates
  - Unimplemented or failing workloads reported strictly as `not_comparable` (zero cherry-picking)

Zero live provider requests. Zero production service load. Zero private data/paths in output.
"""

from __future__ import annotations

import argparse
from concurrent.futures import ThreadPoolExecutor
import hashlib
import http.client
import json
import os
from pathlib import Path
import platform
import random
import shutil
import sqlite3
import statistics
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse

ORACLE_DIR = Path(__file__).resolve().parents[1] / "oracle"
sys.path.insert(0, str(ORACLE_DIR))
import judge  # noqa: E402
import twins  # noqa: E402


# ---------------------------------------------------------------------------
# Host / Resource / Process Accounting Helpers (macOS & Linux)
# ---------------------------------------------------------------------------
def capture_host_metadata() -> dict:
    meta: dict = {
        "os": platform.system(),
        "release": platform.release(),
        "machine": platform.machine(),
        "cpu_count_logical": os.cpu_count(),
        "python_version": platform.python_version(),
        "pss_supported": platform.system() == "Linux",
        "pss_note": "Linux /proc/<pid>/smaps_rollup" if platform.system() == "Linux" else "macos_smaps_unavailable",
    }
    try:
        meta["loadavg_start"] = [round(x, 3) for x in os.getloadavg()]
    except OSError:
        meta["loadavg_start"] = None

    if platform.system() == "Darwin":
        for key, sysctl_key in [
            ("cpu_model", "machdep.cpu.brand_string"),
            ("ram_bytes", "hw.memsize"),
            ("cpu_features", "machdep.cpu.features"),
        ]:
            try:
                val = subprocess.check_output(["sysctl", "-n", sysctl_key], text=True, stderr=subprocess.DEVNULL).strip()
                meta[key] = int(val) if key == "ram_bytes" else val
            except Exception:
                pass
    elif platform.system() == "Linux":
        try:
            cpuinfo = Path("/proc/cpuinfo").read_text(encoding="utf-8", errors="ignore")
            for line in cpuinfo.splitlines():
                if line.startswith("model name") and "cpu_model" not in meta:
                    meta["cpu_model"] = line.split(":", 1)[1].strip()
                if line.startswith("flags") and "cpu_features" not in meta:
                    flags = [f for f in line.split(":", 1)[1].split() if f in ("sse4_2", "avx", "avx2", "bmi2", "aes", "neon")]
                    meta["cpu_features"] = " ".join(sorted(set(flags)))
            meminfo = Path("/proc/meminfo").read_text(encoding="utf-8", errors="ignore")
            for line in meminfo.splitlines():
                if line.startswith("MemTotal:"):
                    meta["ram_bytes"] = int(line.split()[1]) * 1024
                    break
        except Exception:
            pass
    return meta


def parse_ps_cputime_s(raw: str) -> float:
    """Parse ps cputime (`MM:SS.cc` or `HH:MM:SS` or `D-HH:MM:SS`) into seconds."""
    s = raw.strip()
    if not s:
        return 0.0
    days = 0
    if "-" in s:
        d_part, s = s.split("-", 1)
        days = int(d_part)
    parts = s.split(":")
    if len(parts) == 2:
        return days * 86400 + int(parts[0]) * 60 + float(parts[1])
    if len(parts) == 3:
        return days * 86400 + int(parts[0]) * 3600 + int(parts[1]) * 60 + float(parts[2])
    return float(s)


def sample_proc_metrics(pid: int) -> dict:
    """Sample RSS (MB), optional Linux PSS (MB), and cumulative process CPU time (seconds)."""
    rss_mb = 0.0
    pss_mb = None
    cpu_s = 0.0
    if platform.system() == "Linux":
        try:
            stat = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()
            utime, stime = int(stat[11]), int(stat[12])
            cpu_s = (utime + stime) / float(os.sysconf("SC_CLK_TCK"))
        except Exception:
            pass
        try:
            for line in Path(f"/proc/{pid}/status").read_text().splitlines():
                if line.startswith("VmRSS:"):
                    rss_mb = int(line.split()[1]) / 1024.0
                    break
        except Exception:
            pass
        try:
            for line in Path(f"/proc/{pid}/smaps_rollup").read_text().splitlines():
                if line.startswith("Pss:"):
                    pss_mb = int(line.split()[1]) / 1024.0
                    break
        except Exception:
            pass
    else:
        try:
            out = subprocess.check_output(["ps", "-o", "rss=,time=", "-p", str(pid)], text=True, stderr=subprocess.DEVNULL).strip()
            parts = out.split()
            if len(parts) >= 2:
                rss_mb = int(parts[0]) / 1024.0
                cpu_s = parse_ps_cputime_s(parts[1])
        except Exception:
            pass
    return {"rss_mb": rss_mb, "pss_mb": pss_mb, "cpu_s": cpu_s}


class PeakMemorySampler:
    def __init__(self, pid: int, interval_s: float = 0.05):
        self.pid = pid
        self.interval_s = interval_s
        self.peak_rss_mb = 0.0
        self.peak_pss_mb: float | None = None
        self._stop = threading.Event()
        self._thread = threading.Thread(target=self._run, daemon=True)

    def start(self):
        self._sample_once()
        self._thread.start()

    def _sample_once(self):
        m = sample_proc_metrics(self.pid)
        if m["rss_mb"] > self.peak_rss_mb:
            self.peak_rss_mb = m["rss_mb"]
        if m["pss_mb"] is not None:
            if self.peak_pss_mb is None or m["pss_mb"] > self.peak_pss_mb:
                self.peak_pss_mb = m["pss_mb"]

    def _run(self):
        while not self._stop.is_set():
            self._sample_once()
            self._stop.wait(self.interval_s)

    def stop(self) -> dict:
        self._stop.set()
        self._thread.join(timeout=1.0)
        self._sample_once()
        return {
            "peak_rss_mb": round(self.peak_rss_mb, 2),
            "peak_pss_mb": round(self.peak_pss_mb, 2) if self.peak_pss_mb is not None else None,
        }


def percentile(sorted_vals: list[float], p: float) -> float:
    if not sorted_vals:
        return 0.0
    idx = min(len(sorted_vals) - 1, max(0, int(round((len(sorted_vals) - 1) * p))))
    return sorted_vals[idx]


def summarize_samples(vals: list[float]) -> dict:
    sv = sorted(vals)
    q1 = percentile(sv, 0.25)
    q3 = percentile(sv, 0.75)
    return {
        "median": round(statistics.median(sv), 4),
        "iqr": round(q3 - q1, 4),
        "min": round(sv[0], 4),
        "max": round(sv[-1], 4),
        "samples": [round(x, 4) for x in vals],
    }


def fast_http(host: str, port: int, method: str, path: str, body: dict | None = None, headers: dict | None = None, timeout: float = 15.0):
    conn = http.client.HTTPConnection(host, port, timeout=timeout)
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


def sha256_file(path: Path) -> str:
    return "sha256:" + hashlib.sha256(path.read_bytes()).hexdigest()


def canonical_media_digest(items: list[dict]) -> str:
    rows = sorted((str(it.get("title", "")), int(it.get("year") or 0)) for it in items)
    return "sha256:" + hashlib.sha256(json.dumps(rows, separators=(",", ":")).encode("utf-8")).hexdigest()


def seed_synthetic_movie_tree(root: Path, count: int = 200, decoys: int = 50) -> str:
    """Create deterministic synthetic movie library (200 real movies + 50 trailer/sample decoys)."""
    expected_rows = []
    for i in range(1, count + 1):
        year = 1980 + (i % 45)
        title = f"Synthetic Film {i:03d}"
        d = root / f"{title} ({year})"
        d.mkdir(parents=True, exist_ok=True)
        (d / f"{title} ({year}).mkv").write_bytes(f"SYNTH-MOVIE-{i:03d}-".encode("ascii") * 64)
        expected_rows.append((title, year))
        if i <= decoys:
            (d / f"{title} ({year})-trailer.mp4").write_bytes(b"TRAILER-" * 32)
    expected_rows.sort()
    return "sha256:" + hashlib.sha256(json.dumps(expected_rows, separators=(",", ":")).encode("utf-8")).hexdigest()


def wait_ready_timed(port: int, proc: subprocess.Popen, timeout_s: float = 15.0) -> tuple[float, dict]:
    t0 = time.perf_counter()
    deadline = t0 + timeout_s
    while time.perf_counter() < deadline:
        if proc.poll() is not None:
            out = proc.stdout.read() if proc.stdout else ""
            raise RuntimeError(f"candidate exited early rc={proc.returncode}: {out[-400:]}")
        try:
            code, doc = fast_http("127.0.0.1", port, "GET", "/healthz", timeout=1.0)
            if code == 200:
                elapsed_ms = (time.perf_counter() - t0) * 1000.0
                return elapsed_ms, doc
        except Exception:
            pass
        time.sleep(0.01)
    raise RuntimeError(f"candidate did not become ready on /healthz within {timeout_s}s")


# ---------------------------------------------------------------------------
# Workloads W1..W7
# ---------------------------------------------------------------------------
def run_w1_cold_start(program: str, spec_root: Path) -> dict:
    with tempfile.TemporaryDirectory(prefix="yarrr-bench-w1-") as tmp_s:
        tmp = Path(tmp_s)
        port = twins.free_port()
        cfg = judge.write_standard_config(tmp, port, tmp / "yarrr.sqlite", "http://127.0.0.1:1", 1, airvpn_enabled=False, enable_usenet=False)
        env = judge.make_env("bench-key-w1")
        proc = None
        try:
            t_start = time.perf_counter()
            proc = subprocess.Popen(
                [program, "serve", f"--config={cfg}", "--twin-mode"],
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            _, hz = wait_ready_timed(port, proc, timeout_s=15.0)
            cold_ms = (time.perf_counter() - t_start) * 1000.0
            # Correctness gate
            assert isinstance(hz, dict) and hz.get("sqlite_wal") is True and hz.get("status") in ("ok", "degraded"), \
                f"W1 correctness gate failed: invalid /healthz payload {hz}"
            m = sample_proc_metrics(proc.pid)
            return {
                "ok": True,
                "metrics": {
                    "cold_start_ms": round(cold_ms, 3),
                    "idle_rss_mb": round(m["rss_mb"], 2),
                    "idle_pss_mb": round(m["pss_mb"], 2) if m["pss_mb"] is not None else None,
                    "cpu_ms": round(m["cpu_s"] * 1000.0, 3),
                },
            }
        finally:
            judge.stop_proc(proc)


def run_w2_api_read_concurrency(program: str, spec_root: Path) -> dict:
    n_movies = 200
    concurrency = 8
    cold_reqs = 40
    warm_reqs = 400
    with tempfile.TemporaryDirectory(prefix="yarrr-bench-w2-") as tmp_s:
        tmp = Path(tmp_s)
        movies_root = tmp / "movies"
        expected_digest = seed_synthetic_movie_tree(movies_root, count=n_movies, decoys=0)
        port = twins.free_port()
        cfg = judge.write_standard_config(tmp, port, tmp / "yarrr.sqlite", "http://127.0.0.1:1", 1, airvpn_enabled=False, enable_usenet=False)
        env = judge.make_env("bench-key-w2")
        hdrs = {"X-Api-Key": "bench-key-w2"}
        proc = None
        try:
            proc = subprocess.Popen(
                [program, "serve", f"--config={cfg}", "--twin-mode"],
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready_timed(port, proc)
            c, _ = fast_http("127.0.0.1", port, "POST", "/api/v1/root-folders", {"id": "rf-m", "media_type": "movie", "path": str(movies_root)}, hdrs)
            assert c == 201, f"W2 setup root-folder failed: {c}"
            c, ad = fast_http("127.0.0.1", port, "POST", "/api/v1/library/adopt", {"root_folder_id": "rf-m"}, hdrs)
            assert c == 200 and ad.get("adopted_files") == n_movies, f"W2 adopt setup failed: {c} {ad}"

            # Cold-window read check right after fresh reopen (clear process caches)
            judge.stop_proc(proc)
            proc = subprocess.Popen(
                [program, "serve", f"--config={cfg}", "--twin-mode"],
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready_timed(port, proc)

            def do_read(_i: int) -> tuple[float, int, str]:
                t0 = time.perf_counter()
                code, doc = fast_http("127.0.0.1", port, "GET", "/api/v1/media", headers=hdrs)
                dt = (time.perf_counter() - t0) * 1000.0
                items = doc.get("items") if isinstance(doc, dict) else None
                if code != 200 or not isinstance(items, list) or len(items) != n_movies:
                    raise AssertionError(f"W2 correctness failed: code={code} count={len(items) if isinstance(items, list) else None}")
                return dt, len(items), canonical_media_digest(items)

            # Cold window (40 requests, concurrency=8)
            with ThreadPoolExecutor(max_workers=concurrency) as pool:
                cold_res = list(pool.map(do_read, range(cold_reqs)))
            for _, cnt, dig in cold_res:
                assert cnt == n_movies and dig == expected_digest, f"W2 cold digest mismatch: {dig} != {expected_digest}"
            cold_lats = sorted(x[0] for x in cold_res)

            # Warmed steady-state window (400 requests, concurrency=8)
            sampler = PeakMemorySampler(proc.pid)
            sampler.start()
            cpu_before = sample_proc_metrics(proc.pid)["cpu_s"]
            t_wall0 = time.perf_counter()
            with ThreadPoolExecutor(max_workers=concurrency) as pool:
                warm_res = list(pool.map(do_read, range(warm_reqs)))
            wall_s = time.perf_counter() - t_wall0
            cpu_after = sample_proc_metrics(proc.pid)["cpu_s"]
            mem = sampler.stop()

            for _, cnt, dig in warm_res:
                assert cnt == n_movies and dig == expected_digest, f"W2 warm digest mismatch: {dig} != {expected_digest}"
            warm_lats = sorted(x[0] for x in warm_res)
            cpu_ms_per_req = max(0.0, (cpu_after - cpu_before) * 1000.0) / warm_reqs

            return {
                "ok": True,
                "canonical_digest": expected_digest,
                "metrics": {
                    "cold_p50_ms": round(percentile(cold_lats, 0.50), 3),
                    "cold_p95_ms": round(percentile(cold_lats, 0.95), 3),
                    "cold_p99_ms": round(percentile(cold_lats, 0.99), 3),
                    "warm_p50_ms": round(percentile(warm_lats, 0.50), 3),
                    "warm_p95_ms": round(percentile(warm_lats, 0.95), 3),
                    "warm_p99_ms": round(percentile(warm_lats, 0.99), 3),
                    "throughput_req_s": round(warm_reqs / wall_s, 2),
                    "cpu_ms_per_req": round(cpu_ms_per_req, 4),
                    "peak_rss_mb": mem["peak_rss_mb"],
                    "peak_pss_mb": mem["peak_pss_mb"],
                },
            }
        finally:
            judge.stop_proc(proc)


def run_w3_sqlite_write_reopen(program: str, spec_root: Path) -> dict:
    n_rfs, n_profs, n_dls = 50, 25, 25
    total_ops = n_rfs + n_profs + n_dls
    with tempfile.TemporaryDirectory(prefix="yarrr-bench-w3-") as tmp_s:
        tmp = Path(tmp_s)
        db_path = tmp / "yarrr.sqlite"
        port = twins.free_port()
        cfg = judge.write_standard_config(tmp, port, db_path, "http://127.0.0.1:1", 1, airvpn_enabled=False, enable_usenet=False)
        env = judge.make_env("bench-key-w3")
        hdrs = {"X-Api-Key": "bench-key-w3"}
        proc = None
        try:
            proc = subprocess.Popen(
                [program, "serve", f"--config={cfg}", "--twin-mode"],
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready_timed(port, proc)

            sampler = PeakMemorySampler(proc.pid)
            sampler.start()
            cpu_before = sample_proc_metrics(proc.pid)["cpu_s"]
            lats = []
            t_wall0 = time.perf_counter()
            for i in range(n_rfs):
                t0 = time.perf_counter()
                c, _ = fast_http("127.0.0.1", port, "POST", "/api/v1/root-folders",
                                 {"id": f"rf-w3-{i:03d}", "media_type": "movie", "path": str(tmp / f"m-{i:03d}")},
                                 {**hdrs, "Idempotency-Key": f"w3-rf-key-{i:04d}"})
                assert c == 201, f"W3 root-folder write {i} failed: {c}"
                lats.append((time.perf_counter() - t0) * 1000.0)
            for i in range(n_profs):
                t0 = time.perf_counter()
                c, _ = fast_http("127.0.0.1", port, "POST", "/api/v1/profiles", {
                    "id": f"prof-w3-{i:03d}", "name": f"Bench Profile {i:03d}", "is_default": False,
                    "auto_upgrade": False, "primary_resolution": "1080p", "cutoff_quality": "Bluray-1080p",
                    "fallback_resolutions": ["2160p"], "allow_auto_upgrade_to_fallback": False,
                    "size_caps_mb_per_min": {"movie": 33.3, "series": 25.0},
                    "source_priority": {"prefer_usenet_over_bittorrent": True},
                    "torrent_hygiene": {"min_seeders": 1, "metadata_stuck_timeout_seconds": 3600, "no_progress_stall_timeout_seconds": 86400, "reject_poison_files": True, "poison_extensions": [".exe"]},
                    "subtitle_languages": ["en"], "extensions": {},
                }, {**hdrs, "Idempotency-Key": f"w3-pr-key-{i:04d}"})
                assert c == 201, f"W3 profile write {i} failed: {c}"
                lats.append((time.perf_counter() - t0) * 1000.0)
            for i in range(n_dls):
                t0 = time.perf_counter()
                c, _ = fast_http("127.0.0.1", port, "POST", "/api/v1/downloads", {
                    "protocol": "usenet", "release_id": f"rel-w3-{i:03d}",
                    "release_title": f"Synth.Write.{i:03d}.1080p", "download_url": "",
                }, {**hdrs, "Idempotency-Key": f"w3-dl-key-{i:04d}"})
                assert c == 202, f"W3 download write {i} failed: {c}"
                lats.append((time.perf_counter() - t0) * 1000.0)
            wall_s = time.perf_counter() - t_wall0
            cpu_after = sample_proc_metrics(proc.pid)["cpu_s"]
            mem = sampler.stop()

            # Clean close & timed reopen + durability verification
            judge.stop_proc(proc)
            t_reopen0 = time.perf_counter()
            proc = subprocess.Popen(
                [program, "serve", f"--config={cfg}", "--twin-mode"],
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready_timed(port, proc)
            reopen_ms = (time.perf_counter() - t_reopen0) * 1000.0

            c1, rfs = fast_http("127.0.0.1", port, "GET", "/api/v1/root-folders", headers=hdrs)
            c2, profs = fast_http("127.0.0.1", port, "GET", "/api/v1/profiles", headers=hdrs)
            c3, dls = fast_http("127.0.0.1", port, "GET", "/api/v1/downloads", headers=hdrs)
            assert c1 == 200 and len(rfs.get("root_folders") or []) == n_rfs, f"W3 reopen root-folders mismatch: {c1}"
            assert c2 == 200 and len(profs.get("profiles") or []) == n_profs + 1, f"W3 reopen profiles mismatch: {c2}"
            assert c3 == 200 and len(dls.get("downloads") or []) == n_dls, f"W3 reopen downloads mismatch: {c3}"
            judge.stop_proc(proc)
            proc = None
            conn = sqlite3.connect(str(db_path))
            integ = conn.execute("PRAGMA integrity_check;").fetchone()[0]
            conn.close()
            assert integ == "ok", f"W3 integrity_check failed: {integ}"

            lats.sort()
            return {
                "ok": True,
                "metrics": {
                    "write_ops_s": round(total_ops / wall_s, 2),
                    "write_p50_ms": round(percentile(lats, 0.50), 3),
                    "write_p95_ms": round(percentile(lats, 0.95), 3),
                    "write_p99_ms": round(percentile(lats, 0.99), 3),
                    "reopen_ms": round(reopen_ms, 3),
                    "cpu_ms_per_op": round(max(0.0, (cpu_after - cpu_before) * 1000.0) / total_ops, 4),
                    "peak_rss_mb": mem["peak_rss_mb"],
                    "peak_pss_mb": mem["peak_pss_mb"],
                },
            }
        finally:
            judge.stop_proc(proc)


def run_w4_catalog_adopt_scan(program: str, spec_root: Path) -> dict:
    n_movies, n_decoys = 200, 50
    total_files = n_movies + n_decoys
    with tempfile.TemporaryDirectory(prefix="yarrr-bench-w4-") as tmp_s:
        tmp = Path(tmp_s)
        movies_root = tmp / "movies"
        expected_digest = seed_synthetic_movie_tree(movies_root, count=n_movies, decoys=n_decoys)
        port = twins.free_port()
        cfg = judge.write_standard_config(tmp, port, tmp / "yarrr.sqlite", "http://127.0.0.1:1", 1, airvpn_enabled=False, enable_usenet=False)
        env = judge.make_env("bench-key-w4")
        hdrs = {"X-Api-Key": "bench-key-w4"}
        proc = None
        try:
            proc = subprocess.Popen(
                [program, "serve", f"--config={cfg}", "--twin-mode"],
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready_timed(port, proc)
            c, _ = fast_http("127.0.0.1", port, "POST", "/api/v1/root-folders", {"id": "rf-m", "media_type": "movie", "path": str(movies_root)}, hdrs)
            assert c == 201

            sampler = PeakMemorySampler(proc.pid)
            sampler.start()
            cpu0 = sample_proc_metrics(proc.pid)["cpu_s"]
            t0 = time.perf_counter()
            c_cold, ad_cold = fast_http("127.0.0.1", port, "POST", "/api/v1/library/adopt", {"root_folder_id": "rf-m"}, hdrs)
            cold_ms = (time.perf_counter() - t0) * 1000.0
            assert c_cold == 200 and ad_cold.get("adopted_files") == n_movies and ad_cold.get("files_renamed", 0) == 0, \
                f"W4 cold adopt correctness failed: {c_cold} {ad_cold}"

            t1 = time.perf_counter()
            c_warm, ad_warm = fast_http("127.0.0.1", port, "POST", "/api/v1/library/adopt", {"root_folder_id": "rf-m"}, hdrs)
            warm_ms = (time.perf_counter() - t1) * 1000.0
            assert c_warm == 200 and ad_warm.get("files_renamed", 0) == 0, f"W4 warm re-adopt failed: {c_warm} {ad_warm}"
            cpu1 = sample_proc_metrics(proc.pid)["cpu_s"]
            mem = sampler.stop()

            c_m, m_doc = fast_http("127.0.0.1", port, "GET", "/api/v1/media", headers=hdrs)
            items = m_doc.get("items") or []
            dig = canonical_media_digest(items)
            assert c_m == 200 and len(items) == n_movies and dig == expected_digest, \
                f"W4 digest mismatch: len={len(items)} dig={dig}"

            return {
                "ok": True,
                "canonical_digest": dig,
                "metrics": {
                    "cold_adopt_ms": round(cold_ms, 3),
                    "warm_readopt_ms": round(warm_ms, 3),
                    "cpu_ms_per_file": round(max(0.0, (cpu1 - cpu0) * 1000.0) / (2 * total_files), 4),
                    "peak_rss_mb": mem["peak_rss_mb"],
                    "peak_pss_mb": mem["peak_pss_mb"],
                },
            }
        finally:
            judge.stop_proc(proc)


def run_w5_mixed_api_workload(program: str, spec_root: Path) -> dict:
    concurrency = 8
    warmup_n = 24
    total_n = 240
    seeds_dir = spec_root / ".spec/twins/seeds"
    with tempfile.TemporaryDirectory(prefix="yarrr-bench-w5-") as tmp_s:
        tmp = Path(tmp_s)
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir)
        movies_root = tmp / "movies"
        movies_root.mkdir()
        port = twins.free_port()
        cfg = judge.write_standard_config(tmp, port, tmp / "yarrr.sqlite", suite.base_url, suite.nntp.port)
        env = judge.make_env("bench-key-w5")
        hdrs = {"X-Api-Key": "bench-key-w5"}
        proc = None
        try:
            proc = subprocess.Popen(
                [program, "serve", f"--config={cfg}", "--twin-mode"],
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready_timed(port, proc)
            assert fast_http("127.0.0.1", port, "POST", "/api/v1/root-folders", {"id": "rf-m", "media_type": "movie", "path": str(movies_root)}, hdrs)[0] == 201
            judge.seed_indexers(f"http://127.0.0.1:{port}", suite.base_url, hdrs)
            c, col = fast_http("127.0.0.1", port, "POST", "/api/v1/collections", {"tmdb_id": 726871, "root_folder_id": "rf-m", "monitored": True}, hdrs)
            assert c == 201
            dune2_id = [it["id"] for it in col["items"] if it["tmdb_id"] == 693134][0]

            def do_op(idx: int) -> float:
                mod = idx % 20
                t0 = time.perf_counter()
                if mod < 14:  # 70% GET /api/v1/media
                    code, doc = fast_http("127.0.0.1", port, "GET", "/api/v1/media", headers=hdrs)
                    assert code == 200 and len(doc.get("items") or []) == 2, f"W5 media failed: {code}"
                elif mod < 17:  # 15% POST /api/v1/releases/search
                    code, doc = fast_http("127.0.0.1", port, "POST", "/api/v1/releases/search", {"media_item_id": dune2_id}, hdrs)
                    ranked = doc.get("ranked") or []
                    assert code == 200 and ranked and ranked[0].get("protocol") == "usenet", f"W5 search failed: {code} {doc}"
                    assert "CANARY-NZBGEEK-SECRET-999" not in json.dumps(doc), "W5 secret leaked!"
                else:  # 15% GET /api/v1/downloads
                    code, doc = fast_http("127.0.0.1", port, "GET", "/api/v1/downloads", headers=hdrs)
                    assert code == 200 and "downloads" in doc, f"W5 downloads failed: {code}"
                return (time.perf_counter() - t0) * 1000.0

            with ThreadPoolExecutor(max_workers=concurrency) as pool:
                list(pool.map(do_op, range(warmup_n)))

            sampler = PeakMemorySampler(proc.pid)
            sampler.start()
            cpu0 = sample_proc_metrics(proc.pid)["cpu_s"]
            t_wall0 = time.perf_counter()
            with ThreadPoolExecutor(max_workers=concurrency) as pool:
                lats = list(pool.map(do_op, range(total_n)))
            wall_s = time.perf_counter() - t_wall0
            cpu1 = sample_proc_metrics(proc.pid)["cpu_s"]
            mem = sampler.stop()
            lats.sort()

            return {
                "ok": True,
                "metrics": {
                    "throughput_req_s": round(total_n / wall_s, 2),
                    "p50_ms": round(percentile(lats, 0.50), 3),
                    "p95_ms": round(percentile(lats, 0.95), 3),
                    "p99_ms": round(percentile(lats, 0.99), 3),
                    "cpu_ms_per_req": round(max(0.0, (cpu1 - cpu0) * 1000.0) / total_n, 4),
                    "peak_rss_mb": mem["peak_rss_mb"],
                    "peak_pss_mb": mem["peak_pss_mb"],
                },
            }
        finally:
            judge.stop_proc(proc)
            suite.close()


def poll_download_fast(port: int, hdrs: dict, dl_id: str, targets: set[str],
                       fail_on: set[str] | None = None, timeout_s: float = 45.0, interval_s: float = 0.02) -> dict:
    deadline = time.perf_counter() + timeout_s
    last = {}
    while time.perf_counter() < deadline:
        code, body = fast_http("127.0.0.1", port, "GET", "/api/v1/downloads", headers=hdrs)
        assert code == 200, f"list downloads failed: {code}"
        for d in (body.get("downloads") or []):
            if d["id"] == dl_id:
                last = d
                if d["status"] in targets:
                    return d
                if fail_on and d["status"] in fail_on:
                    raise AssertionError(f"Download {dl_id} hit unexpected status {d['status']}: {d}")
        time.sleep(interval_s)
    raise AssertionError(f"Download {dl_id} timed out waiting for {targets}; last={last}")


def run_w6_synthetic_nntp_throughput(program: str, spec_root: Path) -> dict:
    payload_mib = 4
    n_segs = 8
    seeds_dir = spec_root / ".spec/twins/seeds"
    raw_video = (b"YARRR-BENCH-NNTP-4MIB-STREAM-012" * (payload_mib * 1024 * 1024 // 32))
    expected_sha = "sha256:" + hashlib.sha256(raw_video).hexdigest()
    zip_bytes = twins.make_zip_bytes([("Dune.Part.Two.2024.1080p.BluRay.mkv", raw_video)])
    seg_size = (len(zip_bytes) + n_segs - 1) // n_segs
    extra_articles = {}
    seg_xml = []
    for i in range(n_segs):
        begin1 = i * seg_size + 1
        end1 = min(len(zip_bytes), (i + 1) * seg_size)
        mid = f"bench-nntp-seg{i+1}@bench.twin"
        extra_articles[mid] = twins.yenc_part("Bench.Dune2.zip", zip_bytes, i + 1, n_segs, begin1, end1)
        seg_xml.append(f'<segment bytes="{end1 - begin1 + 1}" number="{i+1}">{mid}</segment>')
    nzb_bytes = (
        '<?xml version="1.0" encoding="utf-8"?><nzb><file poster="bench" subject="Bench Dune2">'
        '<groups><group>alt.binaries.movies</group></groups><segments>'
        + "".join(seg_xml)
        + "</segments></file></nzb>"
    ).encode("utf-8")

    import http.server

    class NZBSrv(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(200)
            self.send_header("Content-Type", "application/x-nzb")
            self.end_headers()
            self.wfile.write(nzb_bytes)

        def log_message(self, fmt, *a):
            pass

    nzb_port = twins.free_port()
    nzb_srv = http.server.HTTPServer(("127.0.0.1", nzb_port), NZBSrv)
    threading.Thread(target=nzb_srv.serve_forever, daemon=True).start()

    with tempfile.TemporaryDirectory(prefix="yarrr-bench-w6-") as tmp_s:
        tmp = Path(tmp_s)
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir, nntp_extra_articles=extra_articles)
        movies_root = tmp / "movies"
        movies_root.mkdir()
        port = twins.free_port()
        cfg = judge.write_standard_config(tmp, port, tmp / "yarrr.sqlite", suite.base_url, suite.nntp.port, max_nntp_conns=8)
        env = judge.make_env("bench-key-w6")
        hdrs = {"X-Api-Key": "bench-key-w6"}
        proc = None
        try:
            proc = subprocess.Popen(
                [program, "serve", f"--config={cfg}", "--twin-mode"],
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready_timed(port, proc)
            assert fast_http("127.0.0.1", port, "POST", "/api/v1/root-folders", {"id": "rf-m", "media_type": "movie", "path": str(movies_root)}, hdrs)[0] == 201
            c, d2 = fast_http("127.0.0.1", port, "POST", "/api/v1/media", {"media_type": "movie", "tmdb_id": 693134, "root_folder_id": "rf-m"}, hdrs)
            assert c == 201

            sampler = PeakMemorySampler(proc.pid)
            sampler.start()
            cpu0 = sample_proc_metrics(proc.pid)["cpu_s"]
            t0 = time.perf_counter()
            c, dl = fast_http("127.0.0.1", port, "POST", "/api/v1/downloads", {
                "media_item_id": d2["id"], "protocol": "usenet",
                "release_id": "bench-nntp-4mib", "release_title": "Dune.Part.Two.2024.1080p.BluRay",
                "download_url": f"http://127.0.0.1:{nzb_port}/bench.nzb",
            }, hdrs)
            assert c == 202
            done = poll_download_fast(port, hdrs, dl["id"], {"completed"}, fail_on={"failed", "blocklisted"}, timeout_s=45.0, interval_s=0.02)
            wall_s = time.perf_counter() - t0
            cpu1 = sample_proc_metrics(proc.pid)["cpu_s"]
            mem = sampler.stop()

            vid = movies_root / "Dune - Part Two (2024) [tmdbid-693134]" / "Dune - Part Two (2024).mkv"
            assert done["progress_pct"] == 100 and vid.is_file() and sha256_file(vid) == expected_sha, \
                "W6 extracted video SHA-256 mismatch!"
            return {
                "ok": True,
                "payload_sha256": expected_sha,
                "metrics": {
                    "wall_ms": round(wall_s * 1000.0, 2),
                    "throughput_mib_s": round(payload_mib / wall_s, 3),
                    "cpu_ms_per_mib": round(max(0.0, (cpu1 - cpu0) * 1000.0) / payload_mib, 3),
                    "peak_rss_mb": mem["peak_rss_mb"],
                    "peak_pss_mb": mem["peak_pss_mb"],
                },
            }
        finally:
            judge.stop_proc(proc)
            suite.close()
            nzb_srv.shutdown()


def run_w7_synthetic_bt_throughput(program: str, spec_root: Path) -> dict:
    payload_mib = 2
    seeds_dir = spec_root / ".spec/twins/seeds"
    video_bytes = b"YARRR-BENCH-BT-2MIB-SWARM-DATA--" * (payload_mib * 1024 * 1024 // 32)
    expected_sha = "sha256:" + hashlib.sha256(video_bytes).hexdigest()

    with tempfile.TemporaryDirectory(prefix="yarrr-bench-w7-") as tmp_s:
        tmp = Path(tmp_s)
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir)
        # Replace default tiny seeder with deterministic 2 MiB seeder
        suite.bt_seeder.close()
        suite.bt_seeder = twins.PurePythonBTSeeder(
            "Dune.2021.1080p.BluRay.YTS",
            [
                (["README.txt"], b"YTS Bench Seeder\n"),
                (["Dune.2021.1080p.BluRay.YTS.mp4"], video_bytes),
                (["Sample.mp4"], b"SAMPLE-CLIP-" * 512),
            ],
            tracker_url=f"{suite.base_url}/tracker/announce",
            piece_len=32768,
        )
        movies_root = tmp / "movies"
        movies_root.mkdir()
        staging_dir = tmp / "staging"
        port = twins.free_port()
        cfg = judge.write_standard_config(tmp, port, tmp / "yarrr.sqlite", suite.base_url, suite.nntp.port)
        env = judge.make_env("bench-key-w7")
        hdrs = {"X-Api-Key": "bench-key-w7"}
        proc = None
        try:
            proc = subprocess.Popen(
                [program, "serve", f"--config={cfg}", "--twin-mode"],
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready_timed(port, proc)
            assert fast_http("127.0.0.1", port, "POST", "/api/v1/root-folders", {"id": "rf-m", "media_type": "movie", "path": str(movies_root)}, hdrs)[0] == 201
            c, d1 = fast_http("127.0.0.1", port, "POST", "/api/v1/media", {"media_type": "movie", "tmdb_id": 438631, "root_folder_id": "rf-m"}, hdrs)
            assert c == 201

            sampler = PeakMemorySampler(proc.pid)
            sampler.start()
            cpu0 = sample_proc_metrics(proc.pid)["cpu_s"]
            t0 = time.perf_counter()
            c, dl = fast_http("127.0.0.1", port, "POST", "/api/v1/downloads", {
                "media_item_id": d1["id"], "protocol": "bittorrent",
                "release_id": "bench-bt-2mib", "release_title": "Dune.2021.1080p.BluRay.YTS",
                "download_url": f"{suite.base_url}/indexers/torrent/yts-dune1-1080p.torrent",
            }, hdrs)
            assert c == 202
            done = poll_download_fast(port, hdrs, dl["id"], {"seeding"}, fail_on={"failed", "blocklisted"}, timeout_s=45.0, interval_s=0.02)
            wall_s = time.perf_counter() - t0
            cpu1 = sample_proc_metrics(proc.pid)["cpu_s"]
            mem = sampler.stop()

            vid = movies_root / "Dune (2021) [tmdbid-438631]" / "Dune (2021).mp4"
            leftover = list(staging_dir.rglob("*.mp4")) if staging_dir.exists() else []
            assert done.get("zero_duplication_relocated") is True and not leftover and vid.is_file() and sha256_file(vid) == expected_sha, \
                "W7 zero-dup relocated video SHA-256 or staging check failed!"
            return {
                "ok": True,
                "payload_sha256": expected_sha,
                "metrics": {
                    "wall_ms": round(wall_s * 1000.0, 2),
                    "throughput_mib_s": round(payload_mib / wall_s, 3),
                    "cpu_ms_per_mib": round(max(0.0, (cpu1 - cpu0) * 1000.0) / payload_mib, 3),
                    "peak_rss_mb": mem["peak_rss_mb"],
                    "peak_pss_mb": mem["peak_pss_mb"],
                },
            }
        finally:
            judge.stop_proc(proc)
            suite.close()


WORKLOADS = {
    "W1_cold_start_readiness": run_w1_cold_start,
    "W2_api_read_concurrency": run_w2_api_read_concurrency,
    "W3_sqlite_write_reopen": run_w3_sqlite_write_reopen,
    "W4_catalog_adopt_scan": run_w4_catalog_adopt_scan,
    "W5_mixed_api_workload": run_w5_mixed_api_workload,
    "W6_synthetic_nntp_throughput": run_w6_synthetic_nntp_throughput,
    "W7_synthetic_bt_throughput": run_w7_synthetic_bt_throughput,
}


def run_safe(fn, program: str, spec_root: Path) -> dict:
    try:
        return fn(program, spec_root)
    except Exception as exc:
        return {"ok": False, "error": f"{type(exc).__name__}: {exc}"}


def aggregate_candidate(rep_results: list[dict]) -> dict:
    failures = [r["error"] for r in rep_results if not r.get("ok")]
    if failures:
        return {"status": "not_comparable", "ok_reps": len(rep_results) - len(failures), "total_reps": len(rep_results), "failure_reasons": failures}
    metric_keys = [k for k in rep_results[0]["metrics"].keys() if rep_results[0]["metrics"][k] is not None]
    agg = {}
    for k in metric_keys:
        vals = [float(r["metrics"][k]) for r in rep_results if r["metrics"].get(k) is not None]
        if vals:
            agg[k] = summarize_samples(vals)
    return {"status": "ok", "ok_reps": len(rep_results), "total_reps": len(rep_results), "metrics": agg}


def main() -> int:
    ap = argparse.ArgumentParser(description="External AB/BA comparative benchmark driver (WO-BLD-PERF)")
    ap.add_argument("--candidate-a", required=True, help="Path to Reference A executable (e.g. Go b10df51)")
    ap.add_argument("--label-a", default="go-b10df51", help="Human label for Candidate A")
    ap.add_argument("--candidate-b", default="", help="Optional path to Candidate B executable (e.g. Blood v0.0.25)")
    ap.add_argument("--label-b", default="blood-v0.0.25", help="Human label for Candidate B")
    ap.add_argument("--spec-root", default=".", help="Path to Yarrr spec root containing .spec/twins/seeds")
    ap.add_argument("--reps", type=int, default=5, help="Repetitions per workload (minimum 5 for official runs)")
    ap.add_argument("--seed", type=int, default=1227, help="PRNG seed for interleaved AB/BA schedule")
    ap.add_argument("--workloads", default="all", help="Comma-separated workload IDs or 'all'")
    ap.add_argument("--compile-time-a-ms", type=float, default=None, help="Optional measured clean compile time for A (ms)")
    ap.add_argument("--compile-time-b-ms", type=float, default=None, help="Optional measured clean compile time for B (ms)")
    ap.add_argument("--out", required=True, help="Output JSON report path")
    args = ap.parse_args()

    prog_a = Path(args.candidate_a).resolve()
    assert prog_a.is_file() and os.access(prog_a, os.X_OK), f"Candidate A not executable: {prog_a}"
    prog_b = Path(args.candidate_b).resolve() if args.candidate_b else None
    if prog_b is not None:
        assert prog_b.is_file() and os.access(prog_b, os.X_OK), f"Candidate B not executable: {prog_b}"

    spec_root = Path(args.spec_root).resolve()
    selected = list(WORKLOADS.keys()) if args.workloads == "all" else [w.strip() for w in args.workloads.split(",") if w.strip()]
    for w in selected:
        assert w in WORKLOADS, f"Unknown workload {w}"

    rng = random.Random(args.seed)
    host_meta = capture_host_metadata()

    artifacts_meta = {
        args.label_a: {
            "binary_size_bytes": prog_a.stat().st_size,
            "binary_sha256": sha256_file(prog_a),
            "clean_compile_time_ms": args.compile_time_a_ms,
        }
    }
    if prog_b is not None:
        artifacts_meta[args.label_b] = {
            "binary_size_bytes": prog_b.stat().st_size,
            "binary_sha256": sha256_file(prog_b),
            "clean_compile_time_ms": args.compile_time_b_ms,
        }

    report_workloads = {}
    for w_name in selected:
        fn = WORKLOADS[w_name]
        # Build balanced randomized AB/BA schedule for this workload
        if prog_b is not None:
            half = args.reps // 2
            orders = ["A_then_B"] * half + ["B_then_A"] * (args.reps - half)
            rng.shuffle(orders)
        else:
            orders = ["A_only"] * args.reps

        a_reps, b_reps = [], []
        for order in orders:
            if order == "A_only":
                a_reps.append(run_safe(fn, str(prog_a), spec_root))
            elif order == "A_then_B":
                a_reps.append(run_safe(fn, str(prog_a), spec_root))
                b_reps.append(run_safe(fn, str(prog_b), spec_root))
            else:
                b_reps.append(run_safe(fn, str(prog_b), spec_root))
                a_reps.append(run_safe(fn, str(prog_a), spec_root))

        a_agg = aggregate_candidate(a_reps)
        entry: dict = {
            "schedule": orders,
            args.label_a: a_agg,
        }
        if prog_b is not None:
            b_agg = aggregate_candidate(b_reps)
            entry[args.label_b] = b_agg
            if a_agg["status"] == "ok" and b_agg["status"] == "ok":
                ratios = {}
                for k, a_stat in a_agg["metrics"].items():
                    if k in b_agg["metrics"]:
                        paired = []
                        for ra, rb in zip(a_reps, b_reps):
                            va = ra["metrics"].get(k)
                            vb = rb["metrics"].get(k)
                            if va and vb is not None and va > 0:
                                paired.append(vb / va)
                        if paired:
                            ratios[k] = {
                                "paired_ratio_b_over_a_median": round(statistics.median(paired), 4),
                                "paired_ratios": [round(x, 4) for x in paired],
                            }
                entry["comparable"] = True
                entry["status"] = "comparable"
                entry["ratios_b_over_a"] = ratios
            else:
                entry["comparable"] = False
                entry["status"] = "not_comparable"
                entry["ratios_b_over_a"] = None
        else:
            entry["comparable"] = a_agg["status"] == "ok"
            entry["status"] = "baseline_ok" if a_agg["status"] == "ok" else "baseline_failed"
        report_workloads[w_name] = entry

    try:
        host_meta["loadavg_end"] = [round(x, 3) for x in os.getloadavg()]
    except OSError:
        host_meta["loadavg_end"] = None

    report = {
        "schema_version": "1.0.0",
        "work_order": "WO-BLD-PERF",
        "mode": "ab_ba_interleaved_comparison" if prog_b is not None else "reference_baseline",
        "reps_per_workload": args.reps,
        "schedule_seed": args.seed,
        "host_environment_and_confounds": host_meta,
        "build_and_binary_artifacts_separate": artifacts_meta,
        "workloads": report_workloads,
    }
    out_path = Path(args.out)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    print(json.dumps({
        "status": "DONE",
        "mode": report["mode"],
        "out": str(out_path),
        "workload_statuses": {k: v["status"] for k, v in report_workloads.items()},
    }, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
