#!/usr/bin/env python3
"""
Independent Black-Box External Oracle for Yarrr ADV-23 Recovery Pilot.

Judges ANY compiled Yarrr binary strictly through its user-visible binary,
HTTP API (/healthz, /api/v1/*), SQLite state, and synthetic local protocol twins
(TLS NNTP, HTTP NZB/torrent/TMDB/Jellyfin/OpenSubtitles).

Zero imports from candidate source code. Zero reliance on candidate tests.
Zero real data, media, provider credentials, or external network access.
"""

from __future__ import annotations

import argparse
import hashlib
import http.server
import json
import os
from pathlib import Path
import shlex
import socket
import sqlite3
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
import zlib


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def http_json(method: str, url: str, body=None, headers=None, timeout: float = 15.0):
    hdrs = dict(headers or {})
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        hdrs.setdefault("Content-Type", "application/json")
    req = urllib.request.Request(url, data=data, headers=hdrs, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", "replace")
            return resp.status, (json.loads(raw) if raw.strip() else {}), raw
    except urllib.error.HTTPError as exc:
        raw = exc.read().decode("utf-8", "replace")
        try:
            parsed = json.loads(raw) if raw.strip() else {}
        except Exception:
            parsed = {"raw": raw[:300]}
        return exc.code, parsed, raw


def wait_ready(url: str, proc: subprocess.Popen, timeout_s: float = 20.0):
    deadline = time.monotonic() + timeout_s
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            out = proc.stdout.read() if proc.stdout else ""
            raise RuntimeError(f"SUT exited early (code={proc.returncode}): {out[-600:]}")
        try:
            code, body, _ = http_json("GET", url, timeout=2.0)
            if code == 200:
                return body
        except Exception:
            pass
        time.sleep(0.15)
    raise RuntimeError(f"SUT did not become ready at {url} within {timeout_s}s")


def stop_proc(proc: subprocess.Popen | None, hard: bool = False):
    if proc is None:
        return
    if proc.poll() is None:
        if hard:
            proc.kill()
        else:
            proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=5)


def yenc_encode_body(payload: bytes) -> bytes:
    out = bytearray()
    col = 0
    for b in payload:
        c = (b + 42) % 256
        if c in (0x00, 0x0D, 0x0A, ord("=")) or (col == 0 and c == ord(".")):
            out.append(ord("="))
            out.append((c + 64) % 256)
            col += 2
        else:
            out.append(c)
            col += 1
        if col >= 128:
            out.extend(b"\r\n")
            col = 0
    if col > 0:
        out.extend(b"\r\n")
    return bytes(out)


def yenc_single(name: str, payload: bytes) -> bytes:
    crc = zlib.crc32(payload) & 0xFFFFFFFF
    hdr = f"=ybegin line=128 size={len(payload)} name={name}\r\n".encode("ascii")
    ftr = f"=yend size={len(payload)} crc32={crc:08x}\r\n".encode("ascii")
    return hdr + yenc_encode_body(payload) + ftr


def yenc_part(name: str, full: bytes, part_num: int, total: int, begin1: int, end1: int) -> bytes:
    seg = full[begin1 - 1 : end1]
    pcrc = zlib.crc32(seg) & 0xFFFFFFFF
    hdr = (
        f"=ybegin part={part_num} total={total} line=128 size={len(full)} name={name}\r\n"
        f"=ypart begin={begin1} end={end1}\r\n"
    ).encode("ascii")
    if part_num == total:
        fcrc = zlib.crc32(full) & 0xFFFFFFFF
        ftr = f"=yend size={len(seg)} part={part_num} pcrc32={pcrc:08x} crc32={fcrc:08x}\r\n".encode("ascii")
    else:
        ftr = f"=yend size={len(seg)} part={part_num} pcrc32={pcrc:08x}\r\n".encode("ascii")
    return hdr + yenc_encode_body(seg) + ftr


def bencode(obj) -> bytes:
    if isinstance(obj, int):
        return f"i{obj}e".encode("ascii")
    if isinstance(obj, bytes):
        return f"{len(obj)}:".encode("ascii") + obj
    if isinstance(obj, str):
        b = obj.encode("utf-8")
        return f"{len(b)}:".encode("ascii") + b
    if isinstance(obj, list):
        return b"l" + b"".join(bencode(x) for x in obj) + b"e"
    if isinstance(obj, dict):
        items = sorted((k.encode("utf-8") if isinstance(k, str) else k, v) for k, v in obj.items())
        return b"d" + b"".join(bencode(k) + bencode(v) for k, v in items) + b"e"
    raise TypeError(type(obj))


def make_self_signed_cert(tmp: Path) -> tuple[Path, Path]:
    cert = tmp / "nntp.crt"
    key = tmp / "nntp.key"
    subprocess.run(
        [
            "openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
            "-keyout", str(key), "-out", str(cert),
            "-days", "1", "-subj", "/CN=127.0.0.1",
            "-addext", "subjectAltName=IP:127.0.0.1",
        ],
        check=True,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    return cert, key


class SyntheticNNTPServer:
    """Minimal TLS NNTP twin supporting silent socket wedging, per-segment delay, and clean recovery."""

    def __init__(self, cert: Path, key: Path, articles: dict[str, bytes], wedge_first_n: int = 0, seg_delay_s: float = 0.0):
        self.articles = articles
        self.wedge_remaining = wedge_first_n
        self.seg_delay_s = seg_delay_s
        self.lock = threading.Lock()
        self.body_requests = 0
        self.wedged_count = 0
        self.served_count = 0
        self.stop_event = threading.Event()

        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(certfile=str(cert), keyfile=str(key))
        raw_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        raw_sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        raw_sock.bind(("127.0.0.1", 0))
        raw_sock.listen(16)
        raw_sock.settimeout(0.5)
        self.port = raw_sock.getsockname()[1]
        self.raw_sock = raw_sock
        self.ssl_ctx = ctx
        self.thread = threading.Thread(target=self._accept_loop, daemon=True)
        self.thread.start()

    def _accept_loop(self):
        while not self.stop_event.is_set():
            try:
                conn, _ = self.raw_sock.accept()
            except socket.timeout:
                continue
            except OSError:
                break
            threading.Thread(target=self._handle_conn, args=(conn,), daemon=True).start()

    def _handle_conn(self, raw_conn: socket.socket):
        try:
            conn = self.ssl_ctx.wrap_socket(raw_conn, server_side=True)
        except Exception:
            raw_conn.close()
            return
        try:
            conn.settimeout(5.0)
            conn.sendall(b"200 synthetic-nntp-twin ready\r\n")
            buf = b""
            while not self.stop_event.is_set():
                try:
                    chunk = conn.recv(4096)
                except socket.timeout:
                    continue
                if not chunk:
                    break
                buf += chunk
                while b"\n" in buf:
                    line_b, buf = buf.split(b"\n", 1)
                    line = line_b.decode("utf-8", "replace").strip()
                    if line.startswith("AUTHINFO USER"):
                        conn.sendall(b"381 pass\r\n")
                    elif line.startswith("AUTHINFO PASS"):
                        conn.sendall(b"281 ok\r\n")
                    elif line.startswith("BODY "):
                        msg_id = line[5:].strip()
                        with self.lock:
                            self.body_requests += 1
                            should_wedge = self.wedge_remaining > 0
                            if should_wedge:
                                self.wedge_remaining -= 1
                                self.wedged_count += 1
                        if should_wedge:
                            # Hold connection silently open until client closes or test stops
                            conn.settimeout(1.0)
                            while not self.stop_event.is_set():
                                try:
                                    peek = conn.recv(1)
                                    if not peek:
                                        return
                                except socket.timeout:
                                    continue
                                except OSError:
                                    return
                            return
                        if self.seg_delay_s > 0:
                            time.sleep(self.seg_delay_s)
                        payload = self.articles.get(msg_id) or self.articles.get(msg_id.strip("<>"))
                        if payload is None:
                            conn.sendall(b"430 no such article\r\n")
                        else:
                            conn.sendall(f"222 0 {msg_id}\r\n".encode("ascii"))
                            conn.sendall(payload)
                            if not payload.endswith(b"\r\n"):
                                conn.sendall(b"\r\n")
                            conn.sendall(b".\r\n")
                            with self.lock:
                                self.served_count += 1
                    elif line == "QUIT":
                        conn.sendall(b"205 bye\r\n")
                        return
        except OSError:
            pass
        finally:
            try:
                conn.close()
            except Exception:
                pass

    def close(self):
        self.stop_event.set()
        try:
            self.raw_sock.close()
        except Exception:
            pass


class SyntheticHTTPTwin:
    """Minimal HTTP twin for synthetic TMDB, Jellyfin, OpenSubtitles, NZBs, and .torrent files."""

    def __init__(self, routes: dict[str, tuple[int, str, bytes]]):
        self.routes = routes
        self.jellyfin_notifies: list[str] = []
        parent = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                path = self.path.split("?", 1)[0]
                if path in parent.routes:
                    code, ctype, data = parent.routes[path]
                    self.send_response(code)
                    self.send_header("Content-Type", ctype)
                    self.send_header("Content-Length", str(len(data)))
                    self.end_headers()
                    self.wfile.write(data)
                    return
                if path.startswith("/tmdb/movie/"):
                    mid = int(path.rsplit("/", 1)[-1])
                    body = json.dumps({
                        "id": mid,
                        "title": f"Synthetic Pilot Film {mid}",
                        "release_date": "2024-06-01",
                        "runtime": 100,
                        "original_language": "en",
                        "imdb_id": f"tt{mid:07d}",
                    }).encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(body)
                    return
                if path.startswith("/opensubtitles/"):
                    body = json.dumps({"data": []}).encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(body)
                    return
                self.send_response(404)
                self.end_headers()

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0") or "0")
                raw = self.rfile.read(length) if length > 0 else b""
                path = self.path.split("?", 1)[0]
                if path == "/jellyfin/Library/Media/Updated":
                    try:
                        j = json.loads(raw.decode("utf-8"))
                        for u in j.get("Updates", []):
                            parent.jellyfin_notifies.append(u.get("Path", ""))
                    except Exception:
                        pass
                    self.send_response(204)
                    self.end_headers()
                    return
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(b"{}")

            def log_message(self, fmt, *a):
                pass

        self.srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.port = self.srv.server_address[1]
        self.url = f"http://127.0.0.1:{self.port}"
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()

    def close(self):
        self.srv.shutdown()
        self.srv.server_close()


def write_config(
    tmp: Path,
    listen_port: int,
    http_twin_url: str,
    nntp_port: int | None,
    airvpn_enabled: bool = True,
) -> tuple[Path, Path, dict[str, str]]:
    db_path = tmp / "pilot.sqlite"
    staging_dir = tmp / "staging"
    partfile_dir = tmp / "partfiles"
    staging_dir.mkdir(parents=True, exist_ok=True)
    partfile_dir.mkdir(parents=True, exist_ok=True)

    usenet_servers = []
    if nntp_port is not None:
        usenet_servers.append({
            "name": "Synthetic-NNTP",
            "host": "127.0.0.1",
            "port": nntp_port,
            "tls": True,
            "max_connections": 2,
            "username_env": "PILOT_NNTP_USER",
            "password_env": "PILOT_NNTP_PASS",
        })

    cfg = {
        "server": {"listen_addr": f"127.0.0.1:{listen_port}", "enable_mcp_http": True},
        "database": {"path": str(db_path), "wal_mode": True},
        "auth": {"api_key_env": "PILOT_API_KEY", "oidc": {"enabled": False}},
        "airvpn": {
            "enabled": airvpn_enabled,
            "fail_closed": True,
            "wireguard_config_path": "",
            "forwarded_port": 0,
            "auto_heal": False,
        },
        "bittorrent": {
            "staging_dir": str(staging_dir),
            "partfile_dir": str(partfile_dir),
            "zero_duplication_relocate": True,
        },
        "usenet": {"route_usenet_via_vpn": False, "servers": usenet_servers},
        "watcher": {"enabled": False, "auto_failover": False},
        "providers": {
            "tmdb": {"base_url": f"{http_twin_url}/tmdb", "api_key_env": "PILOT_API_KEY"},
            "tvdb": {"base_url": f"{http_twin_url}/tvdb", "api_key_env": "PILOT_API_KEY"},
            "opensubtitles": {"base_url": f"{http_twin_url}/opensubtitles", "api_key_env": "PILOT_API_KEY"},
            "jellyfin": {"base_url": f"{http_twin_url}/jellyfin", "api_key_env": "PILOT_API_KEY"},
            "trakt": {"base_url": f"{http_twin_url}/trakt", "access_token_env": "PILOT_API_KEY"},
        },
    }
    cfg_path = tmp / "config.json"
    cfg_path.write_text(json.dumps(cfg, indent=2), encoding="utf-8")
    env = os.environ.copy()
    env["PILOT_API_KEY"] = "pilot-synthetic-api-key-0001"
    env["PILOT_NNTP_USER"] = "pilotuser"
    env["PILOT_NNTP_PASS"] = "pilotpass"
    return cfg_path, db_path, env


def start_sut(binary: str, cfg_path: Path, env: dict[str, str], twin_mode: bool = True) -> subprocess.Popen:
    cmd = [binary, "serve", f"--config={cfg_path}"]
    if twin_mode:
        cmd.append("--twin-mode")
    return subprocess.Popen(
        cmd,
        cwd=str(cfg_path.parent),
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
    )


def check_ghost_blocklist_reconcile(binary: str) -> tuple[bool, str, dict]:
    with tempfile.TemporaryDirectory(prefix="pilot-ghost-") as td:
        tmp = Path(td)
        http_twin = SyntheticHTTPTwin({})
        port = free_port()
        cfg_path, db_path, env = write_config(tmp, port, http_twin.url, None, airvpn_enabled=True)
        url = f"http://127.0.0.1:{port}"
        hdrs = {"X-Api-Key": env["PILOT_API_KEY"]}
        proc = None
        try:
            proc = start_sut(binary, cfg_path, env, twin_mode=True)
            wait_ready(f"{url}/healthz", proc)
            stop_proc(proc, hard=True)

            conn = sqlite3.connect(str(db_path))
            conn.execute(
                "INSERT INTO downloads (id, media_item_id, episode_id, indexer_id, protocol, release_id, release_title, info_hash, status, progress_pct, download_url) "
                "VALUES ('dl-pilot-ghost', NULL, NULL, NULL, 'usenet', 'rel-pilot-ghost', 'Synthetic.Ghost.2025.1080p', '', 'downloading', 0.0, '')"
            )
            conn.execute(
                "INSERT INTO blocklist (id, media_item_id, episode_id, protocol, release_id, info_hash, release_title, reason) "
                "VALUES ('bl-pilot-ghost', NULL, NULL, 'usenet', 'rel-pilot-ghost', '', 'Synthetic.Ghost.2025.1080p', 'nntp_missing_article')"
            )
            conn.commit()
            conn.close()

            proc = start_sut(binary, cfg_path, env, twin_mode=True)
            hz = wait_ready(f"{url}/healthz", proc)
            code, dl_body, _ = http_json("GET", f"{url}/api/v1/downloads", headers=hdrs)
            if code != 200:
                return False, f"GET /api/v1/downloads returned HTTP {code}", {}
            by_id = {d["id"]: d for d in dl_body.get("downloads", [])}
            ghost = by_id.get("dl-pilot-ghost", {})
            rec = hz.get("recovery")

            # Restart a second time to verify idempotency
            stop_proc(proc, hard=False)
            proc = start_sut(binary, cfg_path, env, twin_mode=True)
            hz2 = wait_ready(f"{url}/healthz", proc)
            _, dl_body2, _ = http_json("GET", f"{url}/api/v1/downloads", headers=hdrs)
            ghost2 = {d["id"]: d for d in dl_body2.get("downloads", [])}.get("dl-pilot-ghost", {})

            obs = {
                "status_after_restart_1": ghost.get("status"),
                "error_code_after_restart_1": ghost.get("error_code"),
                "status_after_restart_2": ghost2.get("status"),
                "healthz_has_recovery": isinstance(rec, dict),
                "ghost_reconciled_count_1": (rec or {}).get("ghost_blocklists_reconciled"),
                "ghost_reconciled_count_2": (hz2.get("recovery") or {}).get("ghost_blocklists_reconciled"),
            }
            if ghost.get("status") != "blocklisted":
                return False, f"ghost downloading row not healed to blocklisted (got status={ghost.get('status')!r})", obs
            if ghost.get("error_code") != "nntp_missing_article":
                return False, f"ghost row missing preserved blocklist reason (got error_code={ghost.get('error_code')!r})", obs
            if not isinstance(rec, dict) or rec.get("ghost_blocklists_reconciled", 0) < 1:
                return False, f"/healthz missing recovery.ghost_blocklists_reconciled >= 1 (got {rec!r})", obs
            if ghost2.get("status") != "blocklisted" or (hz2.get("recovery") or {}).get("ghost_blocklists_reconciled", 0) != 0:
                return False, f"ghost reconciliation not idempotent on 2nd restart: {obs}", obs
            return True, "ghost active row healed idempotently to blocklisted with /healthz telemetry", obs
        finally:
            stop_proc(proc, hard=True)
            http_twin.close()


def check_bounded_escalation_no_retry_storm(binary: str) -> tuple[bool, str, dict]:
    with tempfile.TemporaryDirectory(prefix="pilot-esc-") as td:
        tmp = Path(td)
        http_twin = SyntheticHTTPTwin({})
        port = free_port()
        cfg_path, db_path, env = write_config(tmp, port, http_twin.url, None, airvpn_enabled=True)
        url = f"http://127.0.0.1:{port}"
        hdrs = {"X-Api-Key": env["PILOT_API_KEY"]}
        proc = None
        try:
            proc = start_sut(binary, cfg_path, env, twin_mode=True)
            wait_ready(f"{url}/healthz", proc)
            stop_proc(proc, hard=True)

            conn = sqlite3.connect(str(db_path))
            cols = {row[1] for row in conn.execute("PRAGMA table_info(downloads)").fetchall()}
            required_cols = {"heartbeat_at", "worker_lease_id", "recovery_attempts", "next_retry_at"}
            missing_cols = sorted(required_cols - cols)
            if missing_cols:
                conn.close()
                return (
                    False,
                    f"durable lease/backoff/recovery_attempts contract absent in schema (missing: {', '.join(missing_cols)}); unbounded retries possible",
                    {"missing_columns": missing_cols},
                )

            conn.execute(
                "INSERT INTO downloads (id, media_item_id, episode_id, indexer_id, protocol, release_id, release_title, info_hash, status, progress_pct, recovery_attempts, download_url) "
                "VALUES ('dl-pilot-exhausted', NULL, NULL, NULL, 'usenet', 'rel-pilot-exhausted', 'Synthetic.Exhausted.2025.1080p', '', 'downloading', 0.0, 3, '')"
            )
            conn.commit()
            conn.close()

            proc = start_sut(binary, cfg_path, env, twin_mode=True)
            hz = wait_ready(f"{url}/healthz", proc)
            _, dl_body, _ = http_json("GET", f"{url}/api/v1/downloads", headers=hdrs)
            ex = {d["id"]: d for d in dl_body.get("downloads", [])}.get("dl-pilot-exhausted", {})
            rec = hz.get("recovery") or {}
            obs = {
                "status": ex.get("status"),
                "error_code": ex.get("error_code"),
                "recovery_attempts": ex.get("recovery_attempts"),
                "escalated_terminal": rec.get("escalated_terminal"),
            }
            if ex.get("status") != "failed" or ex.get("error_code") != "recovery_budget_exhausted":
                return False, f"exhausted recovery budget did not escalate to terminal failed: {obs}", obs
            if rec.get("escalated_terminal", 0) < 1:
                return False, f"/healthz recovery.escalated_terminal < 1: {obs}", obs
            return True, "exhausted job escalated cleanly to terminal failed/recovery_budget_exhausted", obs
        finally:
            stop_proc(proc, hard=True)
            http_twin.close()


def check_nntp_wedged_no_progress_and_recovery(binary: str) -> tuple[bool, str, dict]:
    with tempfile.TemporaryDirectory(prefix="pilot-nntp-") as td:
        tmp = Path(td)
        cert, key = make_self_signed_cert(tmp)
        payload = b"SYNTHETIC-PILOT-VIDEO-STREAM-" * 512
        articles = {"<seg1@pilot.twin>": yenc_single("Synthetic.Pilot.Film.910001.2024.1080p.mkv", payload)}
        nntp = SyntheticNNTPServer(cert, key, articles, wedge_first_n=1, seg_delay_s=0.0)
        nzb_bytes = (
            '<?xml version="1.0" encoding="utf-8"?>'
            '<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">'
            '<file poster="pilot" subject="&quot;Synthetic.Pilot.Film.910001.2024.1080p.mkv&quot; yEnc (1/1)">'
            '<groups><group>alt.binaries.pilot</group></groups>'
            f'<segments><segment bytes="{len(payload)}" number="1">seg1@pilot.twin</segment></segments>'
            '</file></nzb>'
        ).encode("utf-8")
        http_twin = SyntheticHTTPTwin({"/nzb/wedged.nzb": (200, "application/x-nzb", nzb_bytes)})

        port = free_port()
        cfg_path, _, env = write_config(tmp, port, http_twin.url, nntp.port, airvpn_enabled=True)
        url = f"http://127.0.0.1:{port}"
        hdrs = {"X-Api-Key": env["PILOT_API_KEY"]}
        movies_dir = tmp / "movies"
        movies_dir.mkdir(parents=True)
        proc = None
        try:
            proc = start_sut(binary, cfg_path, env, twin_mode=True)
            wait_ready(f"{url}/healthz", proc)

            c, _, _ = http_json("POST", f"{url}/api/v1/root-folders", {"id": "rf-pilot", "media_type": "movie", "path": str(movies_dir)}, hdrs)
            assert c == 201, f"create root folder HTTP {c}"
            c, med, _ = http_json("POST", f"{url}/api/v1/media", {"media_type": "movie", "tmdb_id": 910001, "root_folder_id": "rf-pilot"}, hdrs)
            assert c == 201, f"create media HTTP {c}"
            c, dl, _ = http_json("POST", f"{url}/api/v1/downloads", {
                "media_item_id": med["id"],
                "protocol": "usenet",
                "release_id": "rel-pilot-wedged",
                "release_title": "Synthetic.Pilot.Film.910001.2024.1080p.BluRay",
                "download_url": f"{http_twin.url}/nzb/wedged.nzb",
            }, hdrs)
            assert c in (200, 201, 202), f"enqueue download HTTP {c}: {dl}"
            dl_id = dl["id"]

            t0 = time.monotonic()
            saw_retry_backoff = False
            final_dl = {}
            deadline = t0 + 105.0
            while time.monotonic() < deadline:
                _, dl_body, _ = http_json("GET", f"{url}/api/v1/downloads", headers=hdrs)
                cur = {d["id"]: d for d in dl_body.get("downloads", [])}.get(dl_id, {})
                final_dl = cur
                elapsed = time.monotonic() - t0
                if cur.get("status") == "queued" and cur.get("recovery_attempts", 0) >= 1 and cur.get("next_retry_at"):
                    saw_retry_backoff = True
                if cur.get("status") == "completed":
                    break
                # If still stuck in downloading past 58s with 0 served segments, it failed to abort the wedged socket
                if elapsed > 58.0 and not saw_retry_backoff and cur.get("status") == "downloading":
                    break
                time.sleep(1.0)

            _, hz_end, _ = http_json("GET", f"{url}/healthz")
            obs = {
                "elapsed_s": round(time.monotonic() - t0, 1),
                "final_status": final_dl.get("status"),
                "recovery_attempts": final_dl.get("recovery_attempts"),
                "saw_retry_backoff": saw_retry_backoff,
                "nntp_wedged_requests": nntp.wedged_count,
                "nntp_served_requests": nntp.served_count,
                "active_nntp_conns_end": (hz_end.get("usenet") or {}).get("active_connections"),
                "jellyfin_notified": len(http_twin.jellyfin_notifies) >= 1,
            }
            if not saw_retry_backoff:
                return False, f"wedged NNTP download never aborted/backed off within deadline: {obs}", obs
            if final_dl.get("status") != "completed":
                return False, f"download did not recover to completed after NNTP unwedged: {obs}", obs
            if (hz_end.get("usenet") or {}).get("active_connections", -1) != 0:
                return False, f"NNTP connections leaked after recovery: {obs}", obs
            return True, "wedged NNTP aborted cleanly, backed off, and recovered to completed import", obs
        finally:
            stop_proc(proc, hard=True)
            nntp.close()
            http_twin.close()


def check_progress_and_idle_no_false_positive(binary: str) -> tuple[bool, str, dict]:
    with tempfile.TemporaryDirectory(prefix="pilot-slow-") as td:
        tmp = Path(td)
        cert, key = make_self_signed_cert(tmp)
        full = b"SLOW-PROGRESS-PILOT-DATA-" * 240  # 6000 bytes = 3 x 2000
        articles = {
            "<s1@slow.twin>": yenc_part("Synthetic.Slow.910002.2024.1080p.mkv", full, 1, 3, 1, 2000),
            "<s2@slow.twin>": yenc_part("Synthetic.Slow.910002.2024.1080p.mkv", full, 2, 3, 2001, 4000),
            "<s3@slow.twin>": yenc_part("Synthetic.Slow.910002.2024.1080p.mkv", full, 3, 3, 4001, 6000),
        }
        nntp = SyntheticNNTPServer(cert, key, articles, wedge_first_n=0, seg_delay_s=1.2)
        nzb_bytes = (
            '<?xml version="1.0" encoding="utf-8"?>'
            '<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">'
            '<file poster="pilot" subject="&quot;Synthetic.Slow.910002.2024.1080p.mkv&quot; yEnc (1/3)">'
            '<groups><group>alt.binaries.pilot</group></groups>'
            '<segments>'
            '<segment bytes="2000" number="1">s1@slow.twin</segment>'
            '<segment bytes="2000" number="2">s2@slow.twin</segment>'
            '<segment bytes="2000" number="3">s3@slow.twin</segment>'
            '</segments></file></nzb>'
        ).encode("utf-8")
        http_twin = SyntheticHTTPTwin({"/nzb/slow.nzb": (200, "application/x-nzb", nzb_bytes)})

        port = free_port()
        cfg_path, _, env = write_config(tmp, port, http_twin.url, nntp.port, airvpn_enabled=True)
        url = f"http://127.0.0.1:{port}"
        hdrs = {"X-Api-Key": env["PILOT_API_KEY"]}
        movies_dir = tmp / "movies"
        movies_dir.mkdir(parents=True)
        proc = None
        try:
            proc = start_sut(binary, cfg_path, env, twin_mode=True)
            hz_idle = wait_ready(f"{url}/healthz", proc)
            time.sleep(1.5)
            _, dl_idle, _ = http_json("GET", f"{url}/api/v1/downloads", headers=hdrs)
            if len(dl_idle.get("downloads", []) or []) != 0:
                return False, "idle daemon unexpectedly created downloads", {"idle_downloads": dl_idle}

            http_json("POST", f"{url}/api/v1/root-folders", {"id": "rf-pilot", "media_type": "movie", "path": str(movies_dir)}, hdrs)
            _, med, _ = http_json("POST", f"{url}/api/v1/media", {"media_type": "movie", "tmdb_id": 910002, "root_folder_id": "rf-pilot"}, hdrs)
            _, dl, _ = http_json("POST", f"{url}/api/v1/downloads", {
                "media_item_id": med["id"],
                "protocol": "usenet",
                "release_id": "rel-pilot-slow",
                "release_title": "Synthetic.Slow.910002.2024.1080p.BluRay",
                "download_url": f"{http_twin.url}/nzb/slow.nzb",
            }, hdrs)
            dl_id = dl["id"]

            deadline = time.monotonic() + 20.0
            cur = {}
            while time.monotonic() < deadline:
                _, dl_body, _ = http_json("GET", f"{url}/api/v1/downloads", headers=hdrs)
                cur = {d["id"]: d for d in dl_body.get("downloads", [])}.get(dl_id, {})
                if cur.get("status") in ("completed", "failed", "blocklisted"):
                    break
                time.sleep(0.5)

            # Restart and prove completed job stays completed (not re-queued)
            stop_proc(proc, hard=False)
            proc = start_sut(binary, cfg_path, env, twin_mode=True)
            hz_post = wait_ready(f"{url}/healthz", proc)
            _, dl_body2, _ = http_json("GET", f"{url}/api/v1/downloads", headers=hdrs)
            cur2 = {d["id"]: d for d in dl_body2.get("downloads", [])}.get(dl_id, {})

            obs = {
                "idle_status": hz_idle.get("status"),
                "completed_status": cur.get("status"),
                "post_restart_status": cur2.get("status"),
                "recovery_attempts": cur.get("recovery_attempts", 0),
                "stale_reconciled_post": (hz_post.get("recovery") or {}).get("stale_reconciled", 0),
            }
            if cur.get("status") != "completed" or cur2.get("status") != "completed":
                return False, f"slow-but-progressing job did not stay completed: {obs}", obs
            if cur.get("recovery_attempts", 0) != 0:
                return False, f"slow-but-progressing job falsely incurred recovery attempts: {obs}", obs
            return True, "idle daemon and slow-but-progressing download had zero false recoveries", obs
        finally:
            stop_proc(proc, hard=True)
            nntp.close()
            http_twin.close()


def check_vpn_fail_closed_and_bt_lease(binary: str) -> tuple[bool, str, dict]:
    with tempfile.TemporaryDirectory(prefix="pilot-vpn-") as td:
        tmp = Path(td)
        # Build synthetic 1-file .torrent with 0 peers
        payload = b"SYNTHETIC-BT-LEASE-TEST-" * 2048
        piece_len = 16384
        pieces = b"".join(hashlib.sha1(payload[i : i + piece_len]).digest() for i in range(0, len(payload), piece_len))
        tor_bytes = bencode({
            "info": {
                "name": "Synthetic.BT.910003.2024.1080p.mkv",
                "length": len(payload),
                "piece length": piece_len,
                "pieces": pieces,
            }
        })
        http_twin = SyntheticHTTPTwin({"/tor/nopeers.torrent": (200, "application/x-bittorrent", tor_bytes)})
        movies_dir = tmp / "movies"
        movies_dir.mkdir(parents=True)

        # Part A: AirVPN enabled, NO WG config, NO --twin-mode -> fail-closed paused_vpn_down preserved across restart
        port_a = free_port()
        (tmp / "vpndown").mkdir(parents=True, exist_ok=True)
        cfg_a, _, env_a = write_config(tmp / "vpndown", port_a, http_twin.url, None, airvpn_enabled=True)
        url_a = f"http://127.0.0.1:{port_a}"
        hdrs_a = {"X-Api-Key": env_a["PILOT_API_KEY"]}
        proc_a = None
        try:
            proc_a = start_sut(binary, cfg_a, env_a, twin_mode=False)
            hz_a = wait_ready(f"{url_a}/healthz", proc_a)
            if (hz_a.get("airvpn") or {}).get("bittorrent_allowed") is not False:
                return False, f"AirVPN fail-closed violated: {hz_a}", {"healthz_vpndown": hz_a}

            http_json("POST", f"{url_a}/api/v1/root-folders", {"id": "rf-a", "media_type": "movie", "path": str(movies_dir)}, hdrs_a)
            _, med_a, _ = http_json("POST", f"{url_a}/api/v1/media", {"media_type": "movie", "tmdb_id": 910003, "root_folder_id": "rf-a"}, hdrs_a)
            _, dl_a, _ = http_json("POST", f"{url_a}/api/v1/downloads", {
                "media_item_id": med_a["id"],
                "protocol": "bittorrent",
                "release_id": "rel-pilot-vpndown",
                "release_title": "Synthetic.BT.910003.2024.1080p",
                "download_url": f"{http_twin.url}/tor/nopeers.torrent",
            }, hdrs_a)
            time.sleep(1.5)
            stop_proc(proc_a, hard=False)
            proc_a = start_sut(binary, cfg_a, env_a, twin_mode=False)
            wait_ready(f"{url_a}/healthz", proc_a)
            _, dl_list_a, _ = http_json("GET", f"{url_a}/api/v1/downloads", headers=hdrs_a)
            st_a = {d["id"]: d for d in dl_list_a.get("downloads", [])}.get(dl_a["id"], {})
            if st_a.get("status") != "paused_vpn_down" or st_a.get("recovery_attempts", 0) != 0:
                return False, f"VPN-down job was not preserved as paused_vpn_down: {st_a}", {"vpndown_job": st_a}
        finally:
            stop_proc(proc_a, hard=True)

        # Part B: AirVPN UP (--twin-mode), 0-peer .torrent -> stays downloading inside stall window WITH durable lease & heartbeat_at
        port_b = free_port()
        (tmp / "vpnup").mkdir(parents=True, exist_ok=True)
        cfg_b, _, env_b = write_config(tmp / "vpnup", port_b, http_twin.url, None, airvpn_enabled=True)
        url_b = f"http://127.0.0.1:{port_b}"
        hdrs_b = {"X-Api-Key": env_b["PILOT_API_KEY"]}
        proc_b = None
        try:
            proc_b = start_sut(binary, cfg_b, env_b, twin_mode=True)
            wait_ready(f"{url_b}/healthz", proc_b)
            http_json("POST", f"{url_b}/api/v1/root-folders", {"id": "rf-b", "media_type": "movie", "path": str(movies_dir)}, hdrs_b)
            _, med_b, _ = http_json("POST", f"{url_b}/api/v1/media", {"media_type": "movie", "tmdb_id": 910003, "root_folder_id": "rf-b"}, hdrs_b)
            _, dl_b, _ = http_json("POST", f"{url_b}/api/v1/downloads", {
                "media_item_id": med_b["id"],
                "protocol": "bittorrent",
                "release_id": "rel-pilot-bt-lease",
                "release_title": "Synthetic.BT.910003.2024.1080p",
                "download_url": f"{http_twin.url}/tor/nopeers.torrent",
            }, hdrs_b)
            time.sleep(17.0)  # Exceeds 15s durable heartbeat flush interval; well inside 24h stall window
            _, hz_b, _ = http_json("GET", f"{url_b}/healthz")
            _, dl_list_b, _ = http_json("GET", f"{url_b}/api/v1/downloads", headers=hdrs_b)
            st_b = {d["id"]: d for d in dl_list_b.get("downloads", [])}.get(dl_b["id"], {})
            rec_b = hz_b.get("recovery") or {}
            obs = {
                "vpndown_preserved": True,
                "vpnup_bt_status": st_b.get("status"),
                "has_worker_lease_id": bool(st_b.get("worker_lease_id")),
                "has_heartbeat_at": bool(st_b.get("heartbeat_at")),
                "active_leases": rec_b.get("active_leases"),
            }
            if st_b.get("status") != "downloading":
                return False, f"0-peer BT torrent unexpectedly left downloading before stall window: {obs}", obs
            if not st_b.get("worker_lease_id") or not st_b.get("heartbeat_at") or rec_b.get("active_leases", 0) < 1:
                return False, f"BT job missing durable worker_lease_id / heartbeat_at / active_leases: {obs}", obs
            return True, "VPN fail-closed preserved and active BT job persists durable lease & heartbeat", obs
        finally:
            stop_proc(proc_b, hard=True)
            http_twin.close()


CHECKS = {
    "ghost_blocklist_reconcile": check_ghost_blocklist_reconcile,
    "bounded_escalation_no_retry_storm": check_bounded_escalation_no_retry_storm,
    "nntp_wedged_no_progress_and_recovery": check_nntp_wedged_no_progress_and_recovery,
    "progress_and_idle_no_false_positive": check_progress_and_idle_no_false_positive,
    "vpn_fail_closed_and_bt_lease": check_vpn_fail_closed_and_bt_lease,
}


def main() -> int:
    ap = argparse.ArgumentParser(description="Independent black-box ADV-23 oracle")
    ap.add_argument("--binary", required=True, help="Path to compiled yarrr binary")
    ap.add_argument("--check", default="all", choices=["all", *CHECKS.keys()])
    args = ap.parse_args()

    binary = str(Path(args.binary).resolve())
    if not os.path.isfile(binary):
        print(json.dumps({"status": "ERROR", "detail": "binary not found"}))
        return 2

    selected = list(CHECKS.keys()) if args.check == "all" else [args.check]
    results = []
    all_ok = True
    for name in selected:
        t0 = time.monotonic()
        try:
            ok, detail, obs = CHECKS[name](binary)
        except Exception as exc:
            ok, detail, obs = False, f"exception: {exc}", {}
        results.append({
            "id": name,
            "status": "passed" if ok else "failed",
            "duration_s": round(time.monotonic() - t0, 2),
            "detail": detail,
            "observations": obs,
        })
        if not ok:
            all_ok = False

    report = {
        "oracle": "yarrr-adv23-blackbox/v1",
        "binary_sha256": hashlib.sha256(Path(binary).read_bytes()).hexdigest(),
        "verdict": "passed" if all_ok else "failed",
        "checks": results,
    }
    print(json.dumps(report, indent=2))
    return 0 if all_ok else 1


if __name__ == "__main__":
    sys.exit(main())
