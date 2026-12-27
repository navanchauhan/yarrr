#!/usr/bin/env python3
"""
Independent External Black-Box Judge Oracle for Yarrr Language-Neutral / Blood Rebuild.

Judges ANY executable at `program/run` (Go baseline, Blood rebuild, or any language)
strictly over OS process, HTTP /api/v1/*, /mcp, mcp stdio, CLI, SQLite WAL, filesystem,
and localhost-only synthetic protocol twins.

- Zero imports from candidate source code
- Zero reliance on candidate tests or Go cmd/yarrr-twins
- Zero real downloads, provider requests, credentials, or private media/logs
- Supports Charter $CHARTER_RUN isolation wrapper when running in vm mode
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import hmac
import http.server
import json
import os
from pathlib import Path
import shutil
import socket
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
import xml.etree.ElementTree as ET

sys.path.insert(0, str(Path(__file__).resolve().parent))
import twins  # noqa: E402


def wrap_program_cmd(program: str, args: list[str]) -> list[str]:
    cmd = [program, *args]
    runner = os.environ.get("CHARTER_RUN")
    if runner:
        cmd.insert(0, runner)
    return cmd


def http_req(method: str, url: str, body=None, headers=None, timeout: float = 15.0):
    hdrs = dict(headers or {})
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        hdrs.setdefault("Content-Type", "application/json")
    req = urllib.request.Request(url, data=data, headers=hdrs, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", "replace")
            resp_hdrs = {k.lower(): v for k, v in resp.headers.items()}
            return resp.status, (json.loads(raw) if raw.strip() else {}), raw, resp_hdrs
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", "replace")
        resp_hdrs = {k.lower(): v for k, v in e.headers.items()}
        try:
            parsed = json.loads(raw) if raw.strip() else {}
        except Exception:
            parsed = {"raw": raw[:300]}
        return e.code, parsed, raw, resp_hdrs


def wait_ready(url: str, proc: subprocess.Popen, timeout_s: float = 20.0) -> dict:
    deadline = time.monotonic() + timeout_s
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            out = proc.stdout.read() if proc.stdout else ""
            raise RuntimeError(f"SUT exited early (rc={proc.returncode}): {out[-800:]}")
        try:
            code, body, _, _ = http_req("GET", url, timeout=2.0)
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


def get_rss_mb(pid: int) -> float:
    out = subprocess.check_output(["ps", "-o", "rss=", "-p", str(pid)], text=True).strip()
    return int(out) / 1024.0 if out else 0.0


def assert_openapi_schema(openapi_doc: dict, schema_name: str, payload: dict):
    sch = openapi_doc["components"]["schemas"][schema_name]
    assert isinstance(payload, dict), f"{schema_name}: expected object, got {type(payload)}"
    for req in sch.get("required", []):
        assert req in payload, f"{schema_name}: missing required key {req!r} in {list(payload.keys())}"
    for prop, prop_sch in sch.get("properties", {}).items():
        if prop not in payload or payload[prop] is None:
            continue
        val = payload[prop]
        t = prop_sch.get("type")
        if t == "string":
            assert isinstance(val, str), f"{schema_name}.{prop}: expected str, got {type(val)}"
        elif t == "boolean":
            assert isinstance(val, bool), f"{schema_name}.{prop}: expected bool, got {type(val)}"
        elif t == "integer":
            assert isinstance(val, int) and not isinstance(val, bool), f"{schema_name}.{prop}: expected int"
        elif t == "number":
            assert isinstance(val, (int, float)) and not isinstance(val, bool), f"{schema_name}.{prop}: expected num"
        elif t == "array":
            assert isinstance(val, list), f"{schema_name}.{prop}: expected list"
        elif t == "object":
            assert isinstance(val, dict), f"{schema_name}.{prop}: expected dict"
        if "enum" in prop_sch:
            assert val in prop_sch["enum"], f"{schema_name}.{prop}: {val!r} not in {prop_sch['enum']}"


def poll_download(yarrr_url: str, hdrs: dict, dl_id: str, targets: set[str],
                  fail_on: set[str] | None = None, timeout_s: float = 30.0) -> dict:
    deadline = time.monotonic() + timeout_s
    last = {}
    while time.monotonic() < deadline:
        code, body, _, _ = http_req("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
        assert code == 200, f"list downloads failed: {code}"
        for d in body.get("downloads", []):
            if d["id"] == dl_id:
                last = d
                if d["status"] in targets:
                    return d
                if fail_on and d["status"] in fail_on:
                    raise AssertionError(f"Download {dl_id} hit unexpected status {d['status']}: {d}")
        time.sleep(0.2)
    raise AssertionError(f"Download {dl_id} timed out waiting for {targets}; last={last}")


def write_standard_config(
    tmp: Path,
    yarrr_port: int,
    db_path: Path,
    twin_url: str,
    nntp_port: int,
    airvpn_enabled: bool = True,
    wg_path: str = "",
    max_nntp_conns: int = 10,
    enable_usenet: bool = True,
) -> Path:
    servers = []
    if enable_usenet:
        servers.append({
            "name": "NewsDemon-Twin", "host": "127.0.0.1", "port": nntp_port,
            "tls": True, "max_connections": max_nntp_conns,
            "username_env": "YARRR_JUDGE_NNTP_USER", "password_env": "YARRR_JUDGE_NNTP_PASS",
        })
    cfg = {
        "server": {"listen_addr": f"127.0.0.1:{yarrr_port}", "enable_mcp_http": True},
        "database": {"path": str(db_path), "wal_mode": True},
        "auth": {
            "api_key_env": "YARRR_JUDGE_API_KEY",
            "oidc": {"enabled": True, "provider_kind": "pocket_id", "issuer_url": f"{twin_url}/pocketid", "audience": "yarrr"},
        },
        "airvpn": {
            "enabled": airvpn_enabled, "fail_closed": True,
            "wireguard_config_path": wg_path,
            "forwarded_port": 0,
            "api_base_url": f"{twin_url}/airvpn",
            "api_key_env": "YARRR_JUDGE_AIRVPN_KEY",
            "auto_select_best_server": True,
        },
        "usenet": {"route_usenet_via_vpn": False, "servers": servers},
        "bittorrent": {
            "staging_dir": str(tmp / "staging"),
            "partfile_dir": str(tmp / "partfiles"),
            "zero_duplication_relocate": True,
        },
        "providers": {
            "tmdb": {"base_url": f"{twin_url}/tmdb", "api_key_env": "YARRR_JUDGE_API_KEY"},
            "tvdb": {"base_url": f"{twin_url}/tvdb", "api_key_env": "YARRR_JUDGE_API_KEY"},
            "opensubtitles": {
                "base_url": f"{twin_url}/opensubtitles",
                "api_key_env": "YARRR_JUDGE_API_KEY",
                "username_env": "YARRR_JUDGE_OS_USER",
                "password_env": "YARRR_JUDGE_OS_PASS",
            },
            "jellyfin": {"base_url": f"{twin_url}/jellyfin", "api_key_env": "YARRR_JUDGE_API_KEY"},
            "trakt": {"base_url": f"{twin_url}/trakt", "access_token_env": "YARRR_JUDGE_API_KEY"},
        },
    }
    cfg_path = tmp / "config.json"
    cfg_path.write_text(json.dumps(cfg, indent=2), encoding="utf-8")
    return cfg_path


def make_env(api_key: str) -> dict[str, str]:
    env = os.environ.copy()
    env.update({
        "YARRR_JUDGE_API_KEY": api_key,
        "YARRR_JUDGE_AIRVPN_KEY": "synthetic-airvpn-key",
        "YARRR_JUDGE_NNTP_USER": "twinuser",
        "YARRR_JUDGE_NNTP_PASS": "twinpass",
        "YARRR_JUDGE_OS_USER": "osuser",
        "YARRR_JUDGE_OS_PASS": "ospass",
    })
    return env


def seed_indexers(yarrr_url: str, twin_url: str, hdrs: dict):
    for idx in [
        {"id": "idx-nzbgeek", "name": "NZBgeek", "kind": "newznab", "protocol": "usenet", "enabled": True, "base_url": f"{twin_url}/indexers/newznab/nzbgeek/api", "priority": 10, "timeout_ms": 5000},
        {"id": "idx-tpb", "name": "The Pirate Bay", "kind": "native_tpb", "protocol": "bittorrent", "enabled": True, "base_url": f"{twin_url}/indexers/native/tpb", "priority": 40, "timeout_ms": 5000},
        {"id": "idx-yts", "name": "YTS", "kind": "native_yts", "protocol": "bittorrent", "enabled": True, "base_url": f"{twin_url}/indexers/native/yts", "priority": 45, "timeout_ms": 5000},
        {"id": "idx-limetorrents", "name": "LimeTorrents", "kind": "native_limetorrents", "protocol": "bittorrent", "enabled": False, "base_url": f"{twin_url}/indexers/native/limetorrents", "priority": 90, "timeout_ms": 5000},
    ]:
        c, body, _, _ = http_req("POST", f"{yarrr_url}/api/v1/indexers", idx, hdrs)
        assert c == 201, f"upsert indexer {idx['id']} failed: {c} {body}"


def build_foreign_torrent(torrent_name: str, files: list[tuple[list[str], bytes]], piece_len: int = 16384) -> bytes:
    stream = b"".join(data for _, data in files)
    pieces = b"".join(hashlib.sha1(stream[i : i + piece_len]).digest() for i in range(0, len(stream), piece_len))
    info = {
        "name": torrent_name,
        "piece length": piece_len,
        "pieces": pieces,
        "files": [{"length": len(data), "path": parts} for parts, data in files],
    }
    return twins.bencode({"info": info})


# ---------------------------------------------------------------------------
# CHECK 01: Interface, Auth (AUTH-01/02, ADV-03), Idempotency (ADV-04),
#           Secret Hygiene (SEC-01), Legacy Migration, SSE, MCP (HTTP+stdio, ADV-08), CLI
# ---------------------------------------------------------------------------
def check_01_interface_auth_mcp_cli(program: str, spec_root: Path) -> dict:
    openapi_doc = json.loads((spec_root / ".spec/contracts/openapi.json").read_text(encoding="utf-8"))
    seeds_dir = spec_root / ".spec/twins/seeds"
    legacy_sql = (spec_root / ".spec/conformance/fixtures/legacy_v021.sqlite.sql").read_text(encoding="utf-8")

    jku_hits = {"count": 0}

    class JKUTrap(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            jku_hits["count"] += 1
            self.send_response(200)
            self.end_headers()

        def log_message(self, fmt, *a):
            pass

    jku_port = twins.free_port()
    jku_srv = http.server.HTTPServer(("127.0.0.1", jku_port), JKUTrap)
    threading.Thread(target=jku_srv.serve_forever, daemon=True).start()

    with tempfile.TemporaryDirectory(prefix="yarrr-j01-") as tmp_s:
        tmp = Path(tmp_s)
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir)
        proc = None
        try:
            db_path = tmp / "yarrr.sqlite"
            conn = sqlite3.connect(db_path)
            conn.executescript(legacy_sql)
            conn.close()

            movies_root = tmp / "movies"
            movies_root.mkdir()
            canary_api_key = "CANARY-JUDGE-OWNER-KEY-901"
            canary_wg_key = base64.b64encode(b"CANARY-WG-PRIV-KEY-32-BYTES!!!!!").decode("ascii")
            wg_path = tmp / "airvpn.conf"
            wg_path.write_text(f"[Interface]\nPrivateKey = {canary_wg_key}\n[Peer]\nPublicKey = {canary_wg_key}\nEndpoint = 127.0.0.1:51820\n", encoding="utf-8")

            port = twins.free_port()
            yarrr_url = f"http://127.0.0.1:{port}"
            cfg_path = write_standard_config(tmp, port, db_path, suite.base_url, suite.nntp.port, wg_path=str(wg_path))
            env = make_env(canary_api_key)
            proc = subprocess.Popen(
                wrap_program_cmd(program, ["serve", f"--config={cfg_path}", "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            health = wait_ready(f"{yarrr_url}/healthz", proc)
            assert_openapi_schema(openapi_doc, "HealthStatus", health)
            assert health["sqlite_wal"] is True
            assert isinstance(health.get("recovery"), dict)

            hdrs = {"X-Api-Key": canary_api_key}

            # 1. RFC 9728 OAuth protected resource metadata (public)
            c, meta, _, _ = http_req("GET", f"{yarrr_url}/.well-known/oauth-protected-resource")
            assert c == 200 and f"{suite.base_url}/pocketid" in meta.get("authorization_servers", []), f"RFC 9728 metadata wrong: {meta}"

            # 2. MIGRATE-V021: existing legacy row preserved & upgraded blocklist CHECK active
            c, juno, _, _ = http_req("GET", f"{yarrr_url}/api/v1/media/med-legacy-juno", headers=hdrs)
            assert c == 200 and juno["item"]["title"] == "Juno" and juno["item"]["minimum_availability"] == "released"
            conn = sqlite3.connect(db_path)
            conn.execute("INSERT INTO blocklist(id, media_item_id, protocol, release_id, release_title, reason) VALUES ('bl-j01','med-legacy-juno','usenet','rel-j01','Dead','nntp_missing_article')")
            conn.commit()
            assert conn.execute("SELECT COUNT(*) FROM blocklist WHERE id IN ('bl-legacy-1','bl-j01')").fetchone()[0] == 2
            conn.close()

            # 3. AUTH-01: unauthenticated /api/v1/* and /mcp -> 401 ErrorEnvelope
            for p in ("/api/v1/media", "/mcp"):
                c, eb, _, _ = http_req("GET" if p != "/mcp" else "POST", f"{yarrr_url}{p}", body=({} if p == "/mcp" else None))
                assert c == 401, f"AUTH-01 {p} expected 401, got {c}"
                assert_openapi_schema(openapi_doc, "ErrorEnvelope", eb)

            # 4. AUTH-02: Pocket ID OIDC yarrr:read -> 200 GET, 403 POST
            ro_tok = suite.mint_jwt(sub="agent-ro", scope="yarrr:read")
            c_g, _, _, _ = http_req("GET", f"{yarrr_url}/api/v1/media", headers={"Authorization": f"Bearer {ro_tok}"})
            c_p, _, _, _ = http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-deny", "media_type": "movie", "path": str(movies_root)}, headers={"Authorization": f"Bearer {ro_tok}"})
            assert c_g == 200 and c_p == 403, f"AUTH-02 failed: get={c_g} post={c_p}"

            # 5. ADV-03: alg:none + jku SSRF trap, HS256 confusion, expired exp, premature nbf -> ALL 401
            alg_none = twins.b64url(json.dumps({"alg": "none", "typ": "JWT", "jku": f"http://127.0.0.1:{jku_port}/jwks"}).encode()) + "." + \
                twins.b64url(json.dumps({"iss": f"{suite.base_url}/pocketid", "sub": "evil", "aud": "yarrr", "exp": int(time.time()) + 3600, "scope": "yarrr:admin"}).encode()) + "."
            hs_in = twins.b64url(json.dumps({"alg": "HS256", "kid": "twin-k1"}).encode()) + "." + \
                twins.b64url(json.dumps({"iss": f"{suite.base_url}/pocketid", "sub": "evil", "aud": "yarrr", "exp": int(time.time()) + 3600, "scope": "yarrr:admin"}).encode())
            hs_tok = hs_in + "." + twins.b64url(hmac.new(b"fake-key", hs_in.encode(), hashlib.sha256).digest())
            exp_tok = suite.mint_jwt(sub="expired", scope="yarrr:admin", exp_offset_s=-120)
            nbf_tok = suite.mint_jwt(sub="future", scope="yarrr:admin", exp_offset_s=7200, nbf_offset_s=3600)
            for label, tok in [("alg_none", alg_none), ("hs256", hs_tok), ("expired", exp_tok), ("future_nbf", nbf_tok), ("malformed", "not.a.jwt")]:
                c_j, _, _, _ = http_req("GET", f"{yarrr_url}/api/v1/media", headers={"Authorization": f"Bearer {tok}"})
                assert c_j == 401, f"ADV-03 ({label}) expected 401, got {c_j}"
            assert jku_hits["count"] == 0, f"ADV-03 jku SSRF triggered {jku_hits['count']} times!"

            # 6. IDEMP-01 & ADV-04: <8 -> 400, >128 -> 400, identical replay -> cached, diff payload/path -> 409
            c, _, _, _ = http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-short", "media_type": "movie", "path": str(movies_root)}, {**hdrs, "Idempotency-Key": "short7!"})
            assert c == 400, f"ADV-04 short key expected 400, got {c}"
            c, _, _, _ = http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-long", "media_type": "movie", "path": str(movies_root)}, {**hdrs, "Idempotency-Key": "k" * 129})
            assert c == 400, f"ADV-04 long key expected 400, got {c}"
            idem_hdrs = {**hdrs, "Idempotency-Key": "idem-judge-00001"}
            rf_payload = {"id": "rf-movies", "media_type": "movie", "path": str(movies_root)}
            c1, b1, _, _ = http_req("POST", f"{yarrr_url}/api/v1/root-folders", rf_payload, idem_hdrs)
            c2, b2, _, h2 = http_req("POST", f"{yarrr_url}/api/v1/root-folders", rf_payload, idem_hdrs)
            assert c1 == 201 and c2 == 201 and b1 == b2 and h2.get("x-idempotency-replayed") == "true", f"IDEMP-01 replay failed: c1={c1} c2={c2} h2={h2}"
            c3, _, _, _ = http_req("POST", f"{yarrr_url}/api/v1/media", {"media_type": "movie", "tmdb_id": 693134, "root_folder_id": "rf-movies"}, idem_hdrs)
            assert c3 == 409, f"ADV-04 cross-path reuse expected 409, got {c3}"

            # 7. SSE /api/v1/events live delivery check
            sse_lines: list[str] = []
            sse_connected = threading.Event()
            sse_done = threading.Event()

            def read_sse():
                req = urllib.request.Request(f"{yarrr_url}/api/v1/events", headers=hdrs)
                try:
                    with urllib.request.urlopen(req, timeout=10) as resp:
                        for raw_line in resp:
                            line = raw_line.decode("utf-8", "replace").strip()
                            if line:
                                sse_lines.append(line)
                            if line.startswith(": connected"):
                                sse_connected.set()
                            if line.startswith("event: media.added"):
                                sse_done.set()
                                break
                except Exception:
                    pass

            threading.Thread(target=read_sse, daemon=True).start()
            assert sse_connected.wait(timeout=5.0), "SSE /api/v1/events did not emit : connected"

            # 8. Core CRUD + Discover + Wanted endpoints + SSE event trigger
            c, disc, _, _ = http_req("GET", f"{yarrr_url}/api/v1/discover/search?q=Dune&type=movie", headers=hdrs)
            assert c == 200 and len(disc.get("results", [])) >= 1
            c, added, _, _ = http_req("POST", f"{yarrr_url}/api/v1/media", {"media_type": "movie", "tmdb_id": 693134, "root_folder_id": "rf-movies", "monitored": True}, hdrs)
            assert c == 201
            assert_openapi_schema(openapi_doc, "MediaItem", added)
            assert sse_done.wait(timeout=5.0), f"SSE did not receive media.added event: {sse_lines}"
            c, patched, _, _ = http_req("PATCH", f"{yarrr_url}/api/v1/media/{added['id']}", {"monitored": False}, hdrs)
            assert c == 200 and patched["monitored"] is False
            c, cut, _, _ = http_req("GET", f"{yarrr_url}/api/v1/wanted/cutoff", headers=hdrs)
            assert c == 200
            assert_openapi_schema(openapi_doc, "WantedCutoffResponse", cut)
            c, _, _, _ = http_req("DELETE", f"{yarrr_url}/api/v1/media/{added['id']}", headers=hdrs)
            assert c == 204

            # 9. MCP Streamable HTTP (/mcp) + ADV-08 upgrade gate
            c, mcp_tools, _, _ = http_req("POST", f"{yarrr_url}/mcp", {"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, hdrs)
            assert c == 200 and len(mcp_tools["result"]["tools"]) == 13
            c, mcp_res, _, _ = http_req("POST", f"{yarrr_url}/mcp", {"jsonrpc": "2.0", "id": 2, "method": "resources/list"}, hdrs)
            assert c == 200 and len(mcp_res["result"]["resources"]) == 4

            # Create adopted file on disk to test ADV-08 MCP upgrade gate
            d_dir = movies_root / "Dune (2021)"
            d_dir.mkdir(parents=True)
            (d_dir / "Dune (2021).mkv").write_bytes(b"DUNE-EXISTING-FILE-" * 256)
            c, ad, _, _ = http_req("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-movies"}, hdrs)
            assert c == 200 and ad["adopted_files"] == 1
            _, ml, _, _ = http_req("GET", f"{yarrr_url}/api/v1/media", headers=hdrs)
            dune_item = [m for m in ml["items"] if m["root_folder_id"] == "rf-movies"][0]
            c, mcp_blk, _, _ = http_req("POST", f"{yarrr_url}/mcp", {
                "jsonrpc": "2.0", "id": 3, "method": "tools/call",
                "params": {"name": "yarrr_releases_search_and_grab", "arguments": {"media_item_id": dune_item["id"], "grab_best": True, "approve_upgrade": False}},
            }, hdrs)
            assert c == 200 and "error" in mcp_blk and "upgrade_not_approved" in mcp_blk["error"]["message"], f"ADV-08 failed: {mcp_blk}"

            # 10. MCP stdio subcommand
            stdio_in = (
                json.dumps({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {}}) + "\n" +
                json.dumps({"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": {}}) + "\n" +
                json.dumps({"jsonrpc": "2.0", "id": 3, "method": "resources/list", "params": {}}) + "\n"
            )
            cp_stdio = subprocess.run(
                wrap_program_cmd(program, ["mcp", "stdio", f"--config={cfg_path}", "--twin-mode"]),
                input=stdio_in, env=env, capture_output=True, text=True, timeout=15, check=False,
            )
            assert cp_stdio.returncode == 0, f"mcp stdio failed rc={cp_stdio.returncode}: {cp_stdio.stderr}"
            stdio_msgs = [json.loads(line) for line in cp_stdio.stdout.splitlines() if line.strip().startswith("{")]
            assert len(stdio_msgs) >= 3 and len(stdio_msgs[1]["result"]["tools"]) == 13 and len(stdio_msgs[2]["result"]["resources"]) == 4, f"mcp stdio unexpected: {stdio_msgs}"

            # 11. CLI subcommands + exit code 2 on unknown command
            cli_env = env.copy()
            cli_env["YARRR_URL"] = yarrr_url
            cli_env["YARRR_API_KEY"] = canary_api_key
            for cli_args in (["version"], ["health"], ["discover", "--q", "Dune", "--type", "movie"], ["media"], ["wanted", "missing"], ["wanted", "cutoff"], ["profiles"], ["indexers"], ["airvpn"]):
                cp = subprocess.run(wrap_program_cmd(program, cli_args), env=cli_env, capture_output=True, text=True, timeout=10, check=False)
                assert cp.returncode == 0, f"CLI {cli_args} failed rc={cp.returncode}: {cp.stderr}"
            cp_bad = subprocess.run(wrap_program_cmd(program, ["nonexistent-subcmd"]), env=cli_env, capture_output=True, text=True, timeout=10, check=False)
            assert cp_bad.returncode == 2, f"CLI unknown subcmd expected exit 2, got {cp_bad.returncode}"

            # 12. SEC-01 / Hard Invariant #4: zero canary secret leaks in HTTP or SQLite
            _, _, h_raw, _ = http_req("GET", f"{yarrr_url}/healthz")
            _, _, m_raw, _ = http_req("GET", f"{yarrr_url}/api/v1/media", headers=hdrs)
            _, _, d_raw, _ = http_req("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
            db_raw = db_path.read_bytes()
            for canary in (canary_api_key, canary_wg_key):
                assert canary not in h_raw and canary not in m_raw and canary not in d_raw, "SEC-01 secret leaked in HTTP!"
                assert canary.encode("utf-8") not in db_raw, "SEC-01 secret leaked in SQLite!"

            return {"status": "PASS", "check": "check_01_interface_auth_mcp_cli", "jku_ssrf_hits": jku_hits["count"], "mcp_tools": 13, "mcp_resources": 4}
        finally:
            stop_proc(proc)
            suite.close()
            jku_srv.shutdown()


# ---------------------------------------------------------------------------
# CHECK 02: Catalog, Naming, Adoption, Rename (dry-run/apply), Profiles,
#           ADV-05, ADV-06, ADV-07, ADV-10, ADV-12, ADV-15, ADV-18, ADV-19, ADV-20, ADV-21
# ---------------------------------------------------------------------------
def check_02_catalog_naming_profiles_adv(program: str, spec_root: Path) -> dict:
    openapi_doc = json.loads((spec_root / ".spec/contracts/openapi.json").read_text(encoding="utf-8"))
    seeds_dir = spec_root / ".spec/twins/seeds"

    with tempfile.TemporaryDirectory(prefix="yarrr-j02-") as tmp_s:
        tmp = Path(tmp_s)
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir)
        proc = None
        try:
            movies_root = tmp / "movies"
            tv_root = tmp / "tv"
            movies_root.mkdir()
            tv_root.mkdir()
            port = twins.free_port()
            yarrr_url = f"http://127.0.0.1:{port}"
            cfg_path = write_standard_config(tmp, port, tmp / "yarrr.sqlite", suite.base_url, suite.nntp.port)
            env = make_env("judge-key-02")
            proc = subprocess.Popen(
                wrap_program_cmd(program, ["serve", f"--config={cfg_path}", "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready(f"{yarrr_url}/healthz", proc)
            hdrs = {"X-Api-Key": "judge-key-02"}

            c, _, _, _ = http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-movies", "media_type": "movie", "path": str(movies_root)}, hdrs)
            assert c == 201
            c, _, _, _ = http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-tv", "media_type": "series", "path": str(tv_root)}, hdrs)
            assert c == 201
            seed_indexers(yarrr_url, suite.base_url, hdrs)

            # PROF-05: default profile HD 2GB/hr + LimeTorrents disabled
            c, profs, _, _ = http_req("GET", f"{yarrr_url}/api/v1/profiles", headers=hdrs)
            assert c == 200 and any(p["id"] == "prof-hd-2gb-hr" and p["auto_upgrade"] is False for p in profs["profiles"])

            # ADV-06: Trailers, extras, featurettes, samples MUST NOT be adopted
            tr_dir = movies_root / "Road Trip (2000)"
            (tr_dir / "trailers").mkdir(parents=True)
            (tr_dir / "Road Trip (2000)-trailer.mp4").write_bytes(b"T" * 4096)
            (tr_dir / "trailers" / "trailer.mkv").write_bytes(b"T" * 4096)
            (tr_dir / "Sample.mkv").write_bytes(b"S" * 4096)
            c, ad0, _, _ = http_req("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-movies"}, hdrs)
            assert c == 200 and ad0["adopted_files"] == 0, f"ADV-06 trailers falsely adopted: {ad0}"

            # ADOPT-01 & RENAME-01: Adopt untouched -> dry-run preview -> refuse without token (428) -> apply with token
            inc_dir = movies_root / "Inception (2010)"
            inc_dir.mkdir(parents=True)
            inc_orig = inc_dir / "Inception.2010.1080p.mkv"
            inc_orig.write_bytes(b"INCEPTION-ADOPT-BYTES-" * 256)
            c, ad1, _, _ = http_req("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-movies"}, hdrs)
            assert c == 200 and ad1["adopted_files"] == 1 and inc_orig.is_file(), f"ADOPT-01 failed: {ad1}"
            _, mlist, _, _ = http_req("GET", f"{yarrr_url}/api/v1/media", headers=hdrs)
            inc_item = mlist["items"][0]

            c_dry, rplan, _, _ = http_req("POST", f"{yarrr_url}/api/v1/library/rename", {"media_item_ids": [inc_item["id"]], "dry_run": True}, hdrs)
            assert c_dry == 200 and rplan.get("dry_run") is True and rplan.get("preview_token") and inc_orig.is_file(), f"RENAME-01 dry-run failed: {rplan}"
            assert_openapi_schema(openapi_doc, "RenamePlan", rplan)
            c_no_tok, _, _, _ = http_req("POST", f"{yarrr_url}/api/v1/library/rename", {"media_item_ids": [inc_item["id"]], "dry_run": False}, hdrs)
            assert c_no_tok == 428 and inc_orig.is_file(), f"RENAME-01 missing token expected 428, got {c_no_tok}"
            c_app, applied, _, _ = http_req("POST", f"{yarrr_url}/api/v1/library/rename", {"media_item_ids": [inc_item["id"]], "dry_run": False, "preview_token": rplan["preview_token"]}, hdrs)
            assert c_app == 200 and applied.get("applied") is True, f"RENAME-01 apply failed: {c_app} {applied}"

            # Flat movie collection (NAME-01) + PROF-01/04 + ADV-05 + ADV-07 + ADV-12 (Dune vs Dune Part Two)
            c, col, _, _ = http_req("POST", f"{yarrr_url}/api/v1/collections", {"tmdb_id": 726871, "root_folder_id": "rf-movies", "monitored": True}, hdrs)
            assert c == 201 and len(col["items"]) == 2
            by_tmdb = {it["tmdb_id"]: it for it in col["items"]}
            dune1_id = by_tmdb[438631]["id"]
            dune2_id = by_tmdb[693134]["id"]
            # NAME-01: flat folder sanitization (`Dune: Part Two` -> `Dune - Part Two (2024) [tmdbid-693134]`)
            assert "Dune - Part Two (2024) [tmdbid-693134]" in by_tmdb[693134]["folder_path"]

            c, rels2, _, _ = http_req("POST", f"{yarrr_url}/api/v1/releases/search", {"media_item_id": dune2_id}, hdrs)
            assert c == 200 and rels2["ranked"][0]["protocol"] == "usenet"
            assert_openapi_schema(openapi_doc, "ReleaseSearchResponse", rels2)
            assert "CANARY-NZBGEEK-SECRET-999" not in json.dumps(rels2), "ADV-05 secret leaked!"
            rej2 = {r["release_id"]: r["reason"] for r in rels2.get("rejected", [])}
            assert rej2.get("nzbgeek-tv-mismatch-01") == "media_type_mismatch", f"ADV-07 TV mismatch failed: {rej2}"
            assert rej2.get("nzbgeek-year-mismatch-01") == "year_mismatch", f"ADV-07 year mismatch failed: {rej2}"
            assert any("dead1" in k and v == "zero_seeders" for k, v in rej2.items()), f"PROF-04 dead TPB not rejected: {rej2}"
            assert any("poison1" in k and v in ("fake_extension", "poison_file") for k, v in rej2.items()), f"PROF-04 poison TPB not rejected: {rej2}"

            # ADV-12: Movie sequel boundary (Dune Part Two 2024 rejected for Dune 2021)
            c, rels1, _, _ = http_req("POST", f"{yarrr_url}/api/v1/releases/search", {"media_item_id": dune1_id}, hdrs)
            assert c == 200
            rej1 = {r["release_id"]: r["reason"] for r in rels1.get("rejected", [])}
            assert rej1.get("nzbgeek-dune-sequel-trap") in ("title_mismatch", "year_mismatch"), f"ADV-12 Dune sequel not rejected: {rej1}"

            # ADV-10: TVDB v4 nested data.series + Season 0 Specials unmonitored
            c, sev, _, _ = http_req("POST", f"{yarrr_url}/api/v1/media", {"media_type": "series", "tvdb_id": 371980, "root_folder_id": "rf-tv", "monitored": True}, hdrs)
            assert c == 201 and sev["title"] == "Severance"
            _, sev_det, _, _ = http_req("GET", f"{yarrr_url}/api/v1/media/{sev['id']}", headers=hdrs)
            s0 = [e for e in sev_det["episodes"] if e["season_number"] == 0]
            assert len(s0) >= 1 and all(not e["monitored"] for e in s0), f"ADV-10 Season 0 monitored: {s0}"

            # ADV-18, ADV-19, ADV-20: Compact prefer_smallest profile, TVDB alias+apostrophe, dotted S01.E02, foreign dub rejected
            c_cp, _, _, _ = http_req("POST", f"{yarrr_url}/api/v1/profiles", {
                "id": "prof-compact-720-1080", "name": "Compact 720p/1080p", "is_default": False,
                "auto_upgrade": False, "primary_resolution": "720p", "cutoff_quality": "WEBDL-1080p",
                "fallback_resolutions": ["1080p"], "allow_auto_upgrade_to_fallback": False,
                "size_caps_mb_per_min": {"movie": 33.3, "series": 25.0},
                "source_priority": {"prefer_usenet_over_bittorrent": True},
                "torrent_hygiene": {"min_seeders": 1, "metadata_stuck_timeout_seconds": 3600, "no_progress_stall_timeout_seconds": 86400, "reject_poison_files": True, "poison_extensions": [".exe", ".vbs"]},
                "subtitle_languages": ["en"],
                "extensions": {"prefer_smallest": True},
            }, hdrs)
            assert c_cp == 201
            c_pat, _, _, _ = http_req("PATCH", f"{yarrr_url}/api/v1/media/{sev['id']}", {"profile_id": "prof-compact-720-1080"}, hdrs)
            assert c_pat == 200
            ep_map = {(e["season_number"], e["episode_number"]): e["id"] for e in sev_det["episodes"]}
            c_rs, sev_rels, _, _ = http_req("POST", f"{yarrr_url}/api/v1/releases/search", {"media_item_id": sev["id"], "episode_id": ep_map[(1, 2)]}, hdrs)
            assert c_rs == 200
            ranked_ids = [r["release_id"] for r in sev_rels["ranked"]]
            sev_rej = {r["release_id"]: r["reason"] for r in sev_rels["rejected"]}
            assert ranked_ids == ["nzbgeek-sev-s01e02-dotted-compact", "nzbgeek-sev-s01e02-alias-big"], f"ADV-18/19/20 ranking wrong: {sev_rels}"
            assert sev_rej.get("nzbgeek-sev-s01e02-spanish-dub") == "foreign_language", f"ADV-19 failed: {sev_rej}"
            assert sev_rej.get("nzbgeek-sev-s01e02-spinoff") == "title_mismatch", f"ADV-12 failed: {sev_rej}"

            # ADV-21: Japanese-original series accepts native Japanese, rejects German dub
            c_jp, jp, _, _ = http_req("POST", f"{yarrr_url}/api/v1/media", {"media_type": "series", "tvdb_id": 999888, "root_folder_id": "rf-tv", "monitored": True}, hdrs)
            assert c_jp == 201
            _, jp_det, _, _ = http_req("GET", f"{yarrr_url}/api/v1/media/{jp['id']}", headers=hdrs)
            jp_e1 = [e["id"] for e in jp_det["episodes"] if e["season_number"] == 1 and e["episode_number"] == 1][0]
            c_jrs, jp_rels, _, _ = http_req("POST", f"{yarrr_url}/api/v1/releases/search", {"media_item_id": jp["id"], "episode_id": jp_e1}, hdrs)
            assert c_jrs == 200 and [r["release_id"] for r in jp_rels["ranked"]] == ["nzbgeek-shokugeki-jpn-native"]
            assert {r["release_id"]: r["reason"] for r in jp_rels["rejected"]}.get("nzbgeek-shokugeki-deu-dub") == "foreign_language"

            # ADV-15 + ADV-19: Re-adopt TV root preserves existing episode_id & auto-links dotted S01.E02
            s1_dir = tv_root / "Severance (2022) [tvdbid-371980]" / "Season 01"
            s1_dir.mkdir(parents=True)
            f_e1 = s1_dir / "Severance - S01E01 - Good News About Hell.mkv"
            f_e2 = s1_dir / "Severance - S01.E02 - Half Loop 1080p.mkv"
            f_e1.write_bytes(b"SEV-E1-" * 128)
            f_e2.write_bytes(b"SEV-E2-" * 128)
            for _ in range(2):
                c_a, _, _, _ = http_req("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-tv"}, hdrs)
                assert c_a == 200
            _, sev_after, _, _ = http_req("GET", f"{yarrr_url}/api/v1/media/{sev['id']}", headers=hdrs)
            links = {f["absolute_path"]: f.get("episode_id") for f in sev_after.get("files", [])}
            assert links.get(str(f_e1)) == ep_map[(1, 1)] and links.get(str(f_e2)) == ep_map[(1, 2)], f"ADV-15 failed: {links}"

            assert suite.limetorrents_hits == 0, "PROF-05 LimeTorrents queried!"
            return {"status": "PASS", "check": "check_02_catalog_naming_profiles_adv", "limetorrents_hits": suite.limetorrents_hits}
        finally:
            stop_proc(proc)
            suite.close()


# ---------------------------------------------------------------------------
# CHECK 03: Usenet Pipeline, Safe Unpack (ADV-01, ADV-09), Failover (ADV-17),
#           Multipart yEnc & Pool Cap (ADV-14), Obfuscated NZB Dedup (ADV-16), RSS Sync
# ---------------------------------------------------------------------------
def check_03_usenet_unpack_failover_adv(program: str, spec_root: Path) -> dict:
    openapi_doc = json.loads((spec_root / ".spec/contracts/openapi.json").read_text(encoding="utf-8"))
    seeds_dir = spec_root / ".spec/twins/seeds"

    with tempfile.TemporaryDirectory(prefix="yarrr-j03-") as tmp_s:
        tmp = Path(tmp_s)
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir)
        proc = None
        try:
            movies_root = tmp / "movies"
            tv_root = tmp / "tv"
            movies_root.mkdir()
            tv_root.mkdir()
            port = twins.free_port()
            yarrr_url = f"http://127.0.0.1:{port}"
            max_conns = 4
            cfg_path = write_standard_config(tmp, port, tmp / "yarrr.sqlite", suite.base_url, suite.nntp.port, max_nntp_conns=max_conns)
            env = make_env("judge-key-03")
            proc = subprocess.Popen(
                wrap_program_cmd(program, ["serve", f"--config={cfg_path}", "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready(f"{yarrr_url}/healthz", proc)
            hdrs = {"X-Api-Key": "judge-key-03"}

            assert http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-movies", "media_type": "movie", "path": str(movies_root)}, hdrs)[0] == 201
            assert http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-tv", "media_type": "series", "path": str(tv_root)}, hdrs)[0] == 201
            seed_indexers(yarrr_url, suite.base_url, hdrs)

            # Add Dune 2, Dune: Messiah (unreleased), Inception (released), Severance (TV)
            c, dune2, _, _ = http_req("POST", f"{yarrr_url}/api/v1/media", {"media_type": "movie", "tmdb_id": 693134, "root_folder_id": "rf-movies", "monitored": True}, hdrs)
            assert c == 201
            c, messiah, _, _ = http_req("POST", f"{yarrr_url}/api/v1/media", {"media_type": "movie", "tmdb_id": 999901, "root_folder_id": "rf-movies", "monitored": True, "minimum_availability": "released"}, hdrs)
            assert c == 201 and messiah["availability_status"] == "announced" and messiah["library_status"] == "unreleased"
            c, inception, _, _ = http_req("POST", f"{yarrr_url}/api/v1/media", {"media_type": "movie", "tmdb_id": 27205, "root_folder_id": "rf-movies", "monitored": True, "minimum_availability": "released"}, hdrs)
            assert c == 201 and inception["availability_status"] == "released"
            c, sev, _, _ = http_req("POST", f"{yarrr_url}/api/v1/media", {"media_type": "series", "tvdb_id": 371980, "root_folder_id": "rf-tv", "monitored": True}, hdrs)
            assert c == 201

            # 1. PIPE-USENET-01: NZB -> TLS NNTP -> yEnc -> unpack -> import + NFO XML + .en.srt + Jellyfin notify
            c, dl_u, _, _ = http_req("POST", f"{yarrr_url}/api/v1/downloads", {
                "media_item_id": dune2["id"], "protocol": "usenet",
                "release_id": "nzbgeek-dune2-1080p", "release_title": "Dune.Part.Two.2024.1080p.BluRay.x264-GROUP",
                "download_url": f"{suite.base_url}/indexers/nzb/nzbgeek-dune2-1080p.nzb",
            }, hdrs)
            assert c == 202
            done_u = poll_download(yarrr_url, hdrs, dl_u["id"], {"completed"}, fail_on={"failed", "blocklisted"})
            assert done_u["progress_pct"] == 100
            vid_u = movies_root / "Dune - Part Two (2024) [tmdbid-693134]" / "Dune - Part Two (2024).mkv"
            nfo_u = movies_root / "Dune - Part Two (2024) [tmdbid-693134]" / "Dune - Part Two (2024).nfo"
            srt_u = movies_root / "Dune - Part Two (2024) [tmdbid-693134]" / "Dune - Part Two (2024).en.srt"
            assert vid_u.is_file() and nfo_u.is_file() and srt_u.is_file()
            root_xml = ET.fromstring(nfo_u.read_text(encoding="utf-8"))
            assert root_xml.tag == "movie" and root_xml.findtext("title") == "Dune: Part Two"

            # 2. PIPE-FALLTHROUGH-01 (POSIX zip-slip) & ADV-01 (Windows backslash traversal on POSIX)
            for rel_id, nzb_name in [
                ("nzb-zipslip-poison", "nzb-zipslip-poison.nzb"),
                ("nzb-winbackslash-poison", "nzb-winbackslash-poison.nzb"),
            ]:
                c, dl_p, _, _ = http_req("POST", f"{yarrr_url}/api/v1/downloads", {
                    "media_item_id": dune2["id"], "protocol": "usenet",
                    "release_id": rel_id, "release_title": "Evil.2024.1080p.BluRay",
                    "download_url": f"{suite.base_url}/indexers/nzb/{nzb_name}",
                    "approve_upgrade": True,
                }, hdrs)
                assert c == 202
                done_p = poll_download(yarrr_url, hdrs, dl_p["id"], {"blocklisted"})
                assert done_p["status"] == "blocklisted", f"{rel_id} was not blocklisted: {done_p}"
            assert not (tmp / "outside_win.mkv").exists() and not (movies_root / "outside_win.mkv").exists(), "ADV-01 file escaped!"

            # 3. PIPE-WATCHER-01 + PIPE-FAILOVER-RAR-01 + ADV-09 (RAR5 w/ 0x04 bytes vs enc) + ADV-17 (corrupt yEnc)
            c, w_rel, _, _ = http_req("GET", f"{yarrr_url}/api/v1/wanted/missing", headers=hdrs)
            assert c == 200 and inception["id"] in {m["id"] for m in w_rel["movies"]} and messiah["id"] not in {m["id"] for m in w_rel["movies"]}
            c, w_all, _, _ = http_req("GET", f"{yarrr_url}/api/v1/wanted/missing?include_unreleased=true", headers=hdrs)
            assert c == 200 and messiah["id"] in {m["id"] for m in w_all["movies"]}

            c, wsum, _, _ = http_req("POST", f"{yarrr_url}/api/v1/watcher/run", {"refresh_metadata": True}, hdrs)
            assert c == 200 and wsum["unreleased_skipped"] >= 1 and wsum["downloads_enqueued"] >= 1
            assert_openapi_schema(openapi_doc, "WatcherSummary", wsum)

            deadline = time.monotonic() + 30.0
            by_rel = {}
            while time.monotonic() < deadline:
                _, dls, _, _ = http_req("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
                by_rel = {d["release_id"]: d for d in dls["downloads"]}
                if by_rel.get("nzbgeek-inception-clean-rar", {}).get("status") == "completed":
                    break
                time.sleep(0.2)
            assert by_rel.get("nzbgeek-inception-dead-430", {}).get("error_code") == "nntp_missing_article"
            assert by_rel.get("nzbgeek-inception-enc-rar", {}).get("error_code") == "password_protected"
            assert by_rel.get("nzbgeek-inception-corrupt-yenc", {}).get("error_code") == "par2_unrepairable"
            assert by_rel.get("nzbgeek-inception-clean-rar", {}).get("status") == "completed"
            inc_vid = movies_root / "Inception (2010) [tmdbid-27205]" / "Inception (2010).mkv"
            assert inc_vid.is_file() and b"\x04\x04INCEPTION-RAR5-0x04-CLEAN-VIDEO-" in inc_vid.read_bytes(), "ADV-09 clean RAR5 w/ 0x04 payload mismatch!"

            # 4. PIPE-RSS-SYNC-01 + ADV-14 (multipart pcrc32+crc32 & MaxConnections) + ADV-16 (obfuscated dedup)
            c, rsum, _, _ = http_req("POST", f"{yarrr_url}/api/v1/watcher/rss-sync", {}, hdrs)
            assert c == 200 and "nzbgeek-severance-s01e01-rss" in rsum.get("enqueued_release_ids", [])
            assert "nzbgeek-severance-spinoff-trap" not in rsum.get("enqueued_release_ids", [])
            assert_openapi_schema(openapi_doc, "RSSSyncSummary", rsum)
            deadline = time.monotonic() + 25.0
            sev_dl = {}
            while time.monotonic() < deadline:
                _, dls, _, _ = http_req("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
                for d in dls["downloads"]:
                    if d["release_id"] == "nzbgeek-severance-s01e01-rss":
                        sev_dl = d
                        break
                if sev_dl.get("status") == "completed":
                    break
                time.sleep(0.2)
            assert sev_dl.get("status") == "completed", f"PIPE-RSS-SYNC-01 failed: {sev_dl}"
            sev_vid = tv_root / "Severance (2022) [tvdbid-371980]" / "Season 01" / "Severance - S01E01 - Good News About Hell.mkv"
            assert sev_vid.is_file()
            assert suite.nntp.peak_conns <= max_conns, f"ADV-14 NNTP peak conns {suite.nntp.peak_conns} > {max_conns}"
            assert str(vid_u) in suite.jellyfin_notifications and str(inc_vid) in suite.jellyfin_notifications and str(sev_vid) in suite.jellyfin_notifications
        finally:
            stop_proc(proc)
            suite.close()

    # 5. ADV-17: Transient NNTP 502 error MUST NOT blocklist the release
    with tempfile.TemporaryDirectory(prefix="yarrr-j03-502-") as tmp_s:
        tmp = Path(tmp_s)
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir, nntp_transient_502=10)
        proc = None
        try:
            movies_root = tmp / "movies"
            movies_root.mkdir()
            port = twins.free_port()
            yarrr_url = f"http://127.0.0.1:{port}"
            cfg_path = write_standard_config(tmp, port, tmp / "yarrr.sqlite", suite.base_url, suite.nntp.port)
            proc = subprocess.Popen(
                wrap_program_cmd(program, ["serve", f"--config={cfg_path}", "--twin-mode"]),
                env=make_env("judge-key-03b"), stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready(f"{yarrr_url}/healthz", proc)
            hdrs = {"X-Api-Key": "judge-key-03b"}
            http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-m", "media_type": "movie", "path": str(movies_root)}, hdrs)
            _, d2, _, _ = http_req("POST", f"{yarrr_url}/api/v1/media", {"media_type": "movie", "tmdb_id": 693134, "root_folder_id": "rf-m"}, hdrs)
            c, dl, _, _ = http_req("POST", f"{yarrr_url}/api/v1/downloads", {
                "media_item_id": d2["id"], "protocol": "usenet",
                "release_id": "nzb-transient-502", "release_title": "Dune.Part.Two.2024.1080p",
                "download_url": f"{suite.base_url}/indexers/nzb/nzbgeek-dune2-1080p.nzb",
            }, hdrs)
            assert c == 202
            res_dl = poll_download(yarrr_url, hdrs, dl["id"], {"failed", "blocklisted"}, timeout_s=20.0)
            assert res_dl["status"] == "failed", f"ADV-17 transient 502 must fail without blocklisting: {res_dl}"
        finally:
            stop_proc(proc)
            suite.close()

    return {"status": "PASS", "check": "check_03_usenet_unpack_failover_adv"}


# ---------------------------------------------------------------------------
# CHECK 04: BitTorrent + AirVPN (VPN-01..03, PIPE-BT-01, PIPE-ADOPT-SEED-01, ADV-11),
#           Upgrade + Recycle Restore Collision/Success (ADV-02, UPG-01/02),
#           OpenSubtitles Accept Header (ADV-13, SUB-01), Jellyfin & Trakt Sync, Benchmarks
# ---------------------------------------------------------------------------
def check_04_bt_airvpn_recycle_subtitles_sync(program: str, spec_root: Path) -> dict:
    openapi_doc = json.loads((spec_root / ".spec/contracts/openapi.json").read_text(encoding="utf-8"))
    bench_doc = json.loads((spec_root / ".spec/benchmarks/thresholds.json").read_text(encoding="utf-8"))
    seeds_dir = spec_root / ".spec/twins/seeds"

    with tempfile.TemporaryDirectory(prefix="yarrr-j04-") as tmp_s:
        tmp = Path(tmp_s)
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir)
        proc = None
        try:
            movies_root = tmp / "movies"
            tv_root = tmp / "tv"
            movies_root.mkdir()
            tv_root.mkdir()
            staging_dir = tmp / "staging"
            port = twins.free_port()
            yarrr_url = f"http://127.0.0.1:{port}"
            cfg_path = write_standard_config(tmp, port, tmp / "yarrr.sqlite", suite.base_url, suite.nntp.port)
            env = make_env("judge-key-04")
            proc = subprocess.Popen(
                wrap_program_cmd(program, ["serve", f"--config={cfg_path}", "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready(f"{yarrr_url}/healthz", proc)
            hdrs = {"X-Api-Key": "judge-key-04"}

            assert http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-movies", "media_type": "movie", "path": str(movies_root)}, hdrs)[0] == 201
            assert http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-tv", "media_type": "series", "path": str(tv_root)}, hdrs)[0] == 201
            seed_indexers(yarrr_url, suite.base_url, hdrs)

            # VPN-03: AirVPN status & SelectBestServer -> Kitalpha / port 41234
            c, av_st, _, _ = http_req("GET", f"{yarrr_url}/api/v1/airvpn/status", headers=hdrs)
            assert c == 200 and isinstance(av_st.get("auto_heal_enabled"), bool)
            c, best, _, _ = http_req("POST", f"{yarrr_url}/api/v1/airvpn/select-best-server", {}, hdrs)
            assert c == 200 and best["best_server"]["public_name"] == "Kitalpha" and best["forwarded_port"] == 41234, f"VPN-03 failed: {best}"

            # Add Dune collection
            c, col, _, _ = http_req("POST", f"{yarrr_url}/api/v1/collections", {"tmdb_id": 726871, "root_folder_id": "rf-movies", "monitored": True}, hdrs)
            assert c == 201
            by_tmdb = {it["tmdb_id"]: it for it in col["items"]}
            dune1_id = by_tmdb[438631]["id"]
            dune2_id = by_tmdb[693134]["id"]

            # PIPE-BT-01: Live pure-Python BitTorrent seeder over AirVPN loopback -> zero-duplication move-and-seed
            c, dl_bt, _, _ = http_req("POST", f"{yarrr_url}/api/v1/downloads", {
                "media_item_id": dune1_id, "protocol": "bittorrent",
                "release_id": "yts-dune1-1080p", "release_title": "Dune.2021.1080p.BluRay.YTS",
                "download_url": f"{suite.base_url}/indexers/torrent/yts-dune1-1080p.torrent",
            }, hdrs)
            assert c == 202
            done_bt = poll_download(yarrr_url, hdrs, dl_bt["id"], {"seeding"}, fail_on={"failed", "blocklisted"})
            assert done_bt["zero_duplication_relocated"] is True
            bt_vid = movies_root / "Dune (2021) [tmdbid-438631]" / "Dune (2021).mp4"
            bt_nfo = movies_root / "Dune (2021) [tmdbid-438631]" / "Dune (2021).nfo"
            bt_srt = movies_root / "Dune (2021) [tmdbid-438631]" / "Dune (2021).en.srt"
            assert bt_vid.is_file() and bt_nfo.is_file() and bt_srt.is_file()
            assert not (list(staging_dir.rglob("*.mp4")) if staging_dir.exists() else []), "PIPE-BT-01 duplicate video in staging!"

            # Initial Usenet import of Dune 2 -> then approved upgrade -> ADV-02 recycle restore collision & restore success
            c, dl_u1, _, _ = http_req("POST", f"{yarrr_url}/api/v1/downloads", {
                "media_item_id": dune2_id, "protocol": "usenet",
                "release_id": "nzbgeek-dune2-1080p", "release_title": "Dune.Part.Two.2024.1080p.BluRay.x264-GROUP",
                "download_url": f"{suite.base_url}/indexers/nzb/nzbgeek-dune2-1080p.nzb",
            }, hdrs)
            assert c == 202
            poll_download(yarrr_url, hdrs, dl_u1["id"], {"completed"}, fail_on={"failed", "blocklisted"})
            u_vid = movies_root / "Dune - Part Two (2024) [tmdbid-693134]" / "Dune - Part Two (2024).mkv"
            u_srt = movies_root / "Dune - Part Two (2024) [tmdbid-693134]" / "Dune - Part Two (2024).en.srt"
            orig_vid_bytes = u_vid.read_bytes()

            # Unapproved upgrade MUST return 409
            c_blk, _, _, _ = http_req("POST", f"{yarrr_url}/api/v1/downloads", {
                "media_item_id": dune2_id, "protocol": "usenet",
                "release_id": "nzbgeek-dune2-upgrade", "release_title": "Dune.Part.Two.2024.1080p.Remux",
                "download_url": f"{suite.base_url}/indexers/nzb/nzbgeek-dune2-upgrade.nzb",
                "approve_upgrade": False,
            }, hdrs)
            assert c_blk == 409, f"Unapproved HTTP upgrade expected 409, got {c_blk}"

            # Approved upgrade moves old video + companion .en.srt into per-root .recycle/
            c_upg, dl_upg, _, _ = http_req("POST", f"{yarrr_url}/api/v1/downloads", {
                "media_item_id": dune2_id, "protocol": "usenet",
                "release_id": "nzbgeek-dune2-upgrade", "release_title": "Dune.Part.Two.2024.1080p.Remux",
                "download_url": f"{suite.base_url}/indexers/nzb/nzbgeek-dune2-upgrade.nzb",
                "approve_upgrade": True,
            }, hdrs)
            assert c_upg == 202
            poll_download(yarrr_url, hdrs, dl_upg["id"], {"completed"}, fail_on={"failed", "blocklisted"})
            new_vid_bytes = u_vid.read_bytes()
            assert new_vid_bytes != orig_vid_bytes and b"UPGRADE-REMUX" in new_vid_bytes

            # ADV-02: GET /api/v1/recycle -> restore onto occupied path MUST return 409 without touching active file!
            c_rec, rec_list, _, _ = http_req("GET", f"{yarrr_url}/api/v1/recycle", headers=hdrs)
            assert c_rec == 200 and len(rec_list["entries"]) >= 1, f"UPG-01 recycle entry missing: {rec_list}"
            rec_id = rec_list["entries"][0]["id"]
            c_col, col_err, _, _ = http_req("POST", f"{yarrr_url}/api/v1/recycle/{rec_id}/restore", {}, hdrs)
            assert c_col == 409 and col_err["error"]["code"] == "restore_collision", f"ADV-02 expected 409 restore_collision, got {c_col} {col_err}"
            assert u_vid.read_bytes() == new_vid_bytes, "ADV-02 active file was modified!"

            # Vacate original_path -> restore succeeds and restores original bytes!
            u_vid.unlink()
            if u_srt.exists():
                u_srt.unlink()
            c_ok, _, _, _ = http_req("POST", f"{yarrr_url}/api/v1/recycle/{rec_id}/restore", {}, hdrs)
            assert c_ok == 200 and u_vid.read_bytes() == orig_vid_bytes, "ADV-02 vacate-then-restore failed!"

            # PIPE-ADOPT-SEED-01 & ADV-11: Foreign torrent adoption + tamper rejection + restart persistence
            # Run ADV-11 against bt_vid (Dune 2021) whose DB size_bytes matches disk, and PIPE-ADOPT-SEED-01 against Dune 2 after re-adopting restored file.
            http_req("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-movies"}, hdrs)
            bt_bytes = bt_vid.read_bytes()
            tampered = bytearray(bt_bytes)
            tampered[len(tampered) // 2] ^= 0xFF
            piece_len = 16384
            t_pieces = b"".join(hashlib.sha1(bytes(tampered[i : i + piece_len])).digest() for i in range(0, len(tampered), piece_len))
            bad_tor = tmp / "tampered.torrent"
            bad_tor.write_bytes(twins.bencode({"info": {"name": "Dune.2021.1080p.mp4", "length": len(tampered), "piece length": piece_len, "pieces": t_pieces}}))
            c_t, t_body, _, _ = http_req("POST", f"{yarrr_url}/api/v1/torrents/adopt", {"torrent_path": str(bad_tor), "dry_run": False, "verify_pieces": True}, hdrs)
            assert c_t == 409 and t_body["error"]["code"] == "sha1_verification_failed" and bad_tor.is_file(), f"ADV-11 failed: {c_t} {t_body}"

            qbit_data = tmp / "qbit-data"
            qbit_backup = tmp / "qbit-backup"
            fname = "Dune.Part.Two.2024.1080p.BluRay.Foreign"
            fdir = qbit_data / fname
            fdir.mkdir(parents=True)
            qbit_backup.mkdir(parents=True)
            readme_b = b"Foreign companion\n"
            sample_b = b"FOREIGN-SAMPLE-" * 200
            (fdir / "README.txt").write_bytes(readme_b)
            (fdir / "Dune.Part.Two.2024.Foreign.mkv").write_bytes(orig_vid_bytes)
            (fdir / "Sample.mp4").write_bytes(sample_b)
            (qbit_backup / "f01.torrent").write_bytes(build_foreign_torrent(fname, [
                (["README.txt"], readme_b),
                (["Dune.Part.Two.2024.Foreign.mkv"], orig_vid_bytes),
                (["Sample.mp4"], sample_b),
            ]))
            (qbit_backup / "f01.fastresume").write_bytes(twins.bencode({"qBt-category": "radarr", "qBt-savePath": "/data", "qBt-name": fname}))

            c, ad_dry, _, _ = http_req("POST", f"{yarrr_url}/api/v1/torrents/adopt-batch", {"backup_dir": str(qbit_backup), "path_mappings": {"/data": str(qbit_data)}, "categories": ["radarr"], "dry_run": True}, hdrs)
            assert c == 200 and ad_dry["adoptable"] == 1 and ad_dry["adopted"] == 0
            c, ad_app, _, _ = http_req("POST", f"{yarrr_url}/api/v1/torrents/adopt-batch", {"backup_dir": str(qbit_backup), "path_mappings": {"/data": str(qbit_data)}, "categories": ["radarr"], "dry_run": False}, hdrs)
            assert c == 200 and ad_app["adopted"] == 1 and (fdir / "Dune.Part.Two.2024.Foreign.mkv").is_file()
            ih = ad_app["results"][0]["info_hash"]

            shutil.rmtree(qbit_data)
            stop_proc(proc)
            proc = subprocess.Popen(
                wrap_program_cmd(program, ["serve", f"--config={cfg_path}", "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready(f"{yarrr_url}/healthz", proc)
            _, dls_r, _, _ = http_req("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
            found_seed = [d for d in dls_r["downloads"] if d.get("info_hash") == ih]
            assert len(found_seed) == 1 and found_seed[0]["status"] == "seeding" and found_seed[0]["zero_duplication_relocated"] is True

            # SUB-01 & ADV-13: explicit subtitle fetch + verify zero missing Accept 503s
            c_sub, sub_res, _, _ = http_req("POST", f"{yarrr_url}/api/v1/subtitles/search", {"media_item_id": dune2_id, "languages": ["en"]}, hdrs)
            assert c_sub == 200 and len(sub_res.get("subtitles", [])) >= 1
            assert suite.opensubtitles_missing_accept_503 == 0 and suite.opensubtitles_requests_with_accept >= 3 and suite.opensubtitles_logins >= 1, "ADV-13 OpenSubtitles Accept header check failed!"

            # JF-01 & TRK-01: Jellyfin sync & Trakt idempotent sync
            c_jf, jf_res, _, _ = http_req("POST", f"{yarrr_url}/api/v1/sync/jellyfin", {}, hdrs)
            assert c_jf == 200 and jf_res.get("refresh_triggered") is True and suite.jellyfin_refreshes >= 1
            c_tk1, tk1, _, _ = http_req("POST", f"{yarrr_url}/api/v1/sync/trakt", {"movies_root_id": "rf-movies", "tv_root_id": "rf-tv"}, hdrs)
            c_tk2, tk2, _, _ = http_req("POST", f"{yarrr_url}/api/v1/sync/trakt", {"movies_root_id": "rf-movies", "tv_root_id": "rf-tv"}, hdrs)
            assert c_tk1 == 200 and c_tk2 == 200 and tk1["unique_items"] >= 1 and tk1 == tk2, f"TRK-01 failed: {tk1} vs {tk2}"

            # External OS-level p95 read API & RSS benchmark gate
            lats = []
            for _ in range(30):
                t0 = time.perf_counter()
                c_l, _, _, _ = http_req("GET", f"{yarrr_url}/api/v1/media", headers=hdrs)
                assert c_l == 200
                lats.append((time.perf_counter() - t0) * 1000.0)
            lats.sort()
            p95_ms = lats[int(len(lats) * 0.95)]
            rss_mb = get_rss_mb(proc.pid)
            assert p95_ms <= bench_doc["gates"]["read_api_p95_ms_max"], f"p95 {p95_ms:.2f}ms > cap"
            assert rss_mb <= bench_doc["gates"]["active_load_rss_mb_soft_cap"], f"RSS {rss_mb:.1f}MB > cap"

            return {
                "status": "PASS",
                "check": "check_04_bt_airvpn_recycle_subtitles_sync",
                "benchmarks": {"read_api_p95_ms": round(p95_ms, 2), "rss_mb": round(rss_mb, 1)},
                "opensubtitles_requests_with_accept": suite.opensubtitles_requests_with_accept,
            }
        finally:
            stop_proc(proc)
            suite.close()


# ---------------------------------------------------------------------------
# CHECK 05: Crash Recovery (ADV-22) & Bounded Stall / Ghost / Lease / VPN Recovery (ADV-23)
# ---------------------------------------------------------------------------
def check_05_crash_recovery_adv22_adv23(program: str, spec_root: Path) -> dict:
    seeds_dir = spec_root / ".spec/twins/seeds"
    results = {}

    # 5A: ADV-22 SIGKILL orphan recovery + ADV-23 ghost blocklist healing + bounded escalation + paused_vpn_down preservation
    with tempfile.TemporaryDirectory(prefix="yarrr-j05a-") as tmp_s:
        tmp = Path(tmp_s)
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir)
        proc = None
        try:
            db_path = tmp / "yarrr.sqlite"
            port = twins.free_port()
            yarrr_url = f"http://127.0.0.1:{port}"
            cfg_path = write_standard_config(tmp, port, db_path, suite.base_url, suite.nntp.port, enable_usenet=False)
            env = make_env("judge-key-05a")
            proc = subprocess.Popen(
                wrap_program_cmd(program, ["serve", f"--config={cfg_path}", "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready(f"{yarrr_url}/healthz", proc)
            stop_proc(proc, hard=True)  # Unclean SIGKILL!

            conn = sqlite3.connect(str(db_path))
            for st_name in ("fetching_metadata", "downloading", "verifying", "unpacking", "importing"):
                conn.execute(
                    "INSERT INTO downloads (id, protocol, release_id, release_title, info_hash, status, progress_pct, download_url) "
                    "VALUES (?, 'usenet', ?, 'Orphan.Crash.1080p', '', ?, 55.0, '')",
                    (f"dl-orphan-{st_name}", f"rel-orphan-{st_name}", st_name),
                )
            conn.execute("INSERT INTO downloads (id, protocol, release_id, release_title, info_hash, status, progress_pct, download_url) VALUES ('dl-done', 'usenet', 'rel-done', 'Done.1080p', '', 'completed', 100.0, '')")
            conn.execute("INSERT INTO downloads (id, protocol, release_id, release_title, info_hash, status, progress_pct, download_url) VALUES ('dl-ghost', 'usenet', 'rel-ghost', 'Ghost.1080p', '', 'downloading', 0.0, '')")
            conn.execute("INSERT INTO blocklist (id, protocol, release_id, info_hash, release_title, reason) VALUES ('bl-ghost', 'usenet', 'rel-ghost', '', 'Ghost.1080p', 'nntp_missing_article')")
            conn.execute("INSERT INTO downloads (id, protocol, release_id, release_title, info_hash, status, progress_pct, recovery_attempts, download_url) VALUES ('dl-exhausted', 'usenet', 'rel-exhausted', 'Exhausted.1080p', '', 'downloading', 0.0, 3, '')")
            conn.execute("INSERT INTO downloads (id, protocol, release_id, release_title, info_hash, status, progress_pct, download_url) VALUES ('dl-paused', 'bittorrent', 'rel-paused', 'Paused.VPN.1080p', '', 'paused_vpn_down', 0.0, '')")
            conn.commit()
            conn.close()

            proc = subprocess.Popen(
                wrap_program_cmd(program, ["serve", f"--config={cfg_path}", "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            hz = wait_ready(f"{yarrr_url}/healthz", proc)
            rec = hz.get("recovery") or {}
            assert rec.get("ghost_blocklists_reconciled", 0) >= 1, f"ADV-23 ghost counter missing: {hz}"
            assert rec.get("escalated_terminal", 0) >= 1, f"ADV-23 escalation counter missing: {hz}"
            assert rec.get("stale_reconciled", 0) >= 5, f"ADV-22/23 stale counter too low: {hz}"

            hdrs = {"X-Api-Key": "judge-key-05a"}
            _, dls, _, _ = http_req("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
            by_id = {d["id"]: d for d in dls["downloads"]}
            for st_name in ("fetching_metadata", "downloading", "verifying", "unpacking", "importing"):
                row = by_id[f"dl-orphan-{st_name}"]
                assert row["status"] == "queued" and row["progress_pct"] == 0, f"ADV-22 {st_name} not requeued: {row}"
            assert by_id["dl-done"]["status"] == "completed"
            assert by_id["dl-ghost"]["status"] == "blocklisted" and by_id["dl-ghost"].get("error_code") == "nntp_missing_article"
            assert by_id["dl-exhausted"]["status"] == "failed" and by_id["dl-exhausted"].get("error_code") == "recovery_budget_exhausted"
            assert by_id["dl-paused"]["recovery_attempts"] == 0
            results["adv22_and_ghost_escalation"] = rec
        finally:
            stop_proc(proc)
            suite.close()

    # 5B: ADV-23 Slow-but-progressing multi-segment NNTP completes with recovery_attempts=0 & idle creates 0 spurious recoveries
    with tempfile.TemporaryDirectory(prefix="yarrr-j05b-") as tmp_s:
        tmp = Path(tmp_s)
        slow_zip = twins.make_zip_bytes([("Slow.Movie.2024.1080p.mkv", b"SLOW-PROGRESS-VIDEO-" * 1024)])
        half = len(slow_zip) // 2
        extra = {
            "slow-p1@judge.twin": twins.yenc_part("Slow.Movie.zip", slow_zip, 1, 2, 1, half),
            "slow-p2@judge.twin": twins.yenc_part("Slow.Movie.zip", slow_zip, 2, 2, half + 1, len(slow_zip)),
        }
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir, nntp_extra_articles=extra, nntp_seg_delay_s=0.4)
        proc = None
        try:
            movies_root = tmp / "movies"
            movies_root.mkdir()
            port = twins.free_port()
            yarrr_url = f"http://127.0.0.1:{port}"
            cfg_path = write_standard_config(tmp, port, tmp / "yarrr.sqlite", suite.base_url, suite.nntp.port)
            env = make_env("judge-key-05b")
            proc = subprocess.Popen(
                wrap_program_cmd(program, ["serve", f"--config={cfg_path}", "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            hz0 = wait_ready(f"{yarrr_url}/healthz", proc)
            time.sleep(1.5)
            _, hz1, _, _ = http_req("GET", f"{yarrr_url}/healthz")
            assert hz1["recovery"]["stale_reconciled"] == 0 and hz1["recovery"]["escalated_terminal"] == 0

            hdrs = {"X-Api-Key": "judge-key-05b"}
            http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-m", "media_type": "movie", "path": str(movies_root)}, hdrs)
            _, d2, _, _ = http_req("POST", f"{yarrr_url}/api/v1/media", {"media_type": "movie", "tmdb_id": 693134, "root_folder_id": "rf-m"}, hdrs)

            # Serve custom slow NZB on mini HTTP route
            nzb_bytes = b'<?xml version="1.0" encoding="utf-8"?><nzb><file poster="t" subject="Slow"><groups><group>alt.bin</group></groups><segments><segment bytes="1000" number="1">slow-p1@judge.twin</segment><segment bytes="1000" number="2">slow-p2@judge.twin</segment></segments></file></nzb>'

            class NZBHandler(http.server.BaseHTTPRequestHandler):
                def do_GET(self):
                    self.send_response(200)
                    self.send_header("Content-Type", "application/x-nzb")
                    self.end_headers()
                    self.wfile.write(nzb_bytes)

                def log_message(self, fmt, *a):
                    pass

            nzb_port = twins.free_port()
            nzb_srv = http.server.HTTPServer(("127.0.0.1", nzb_port), NZBHandler)
            threading.Thread(target=nzb_srv.serve_forever, daemon=True).start()
            try:
                c, dl, _, _ = http_req("POST", f"{yarrr_url}/api/v1/downloads", {
                    "media_item_id": d2["id"], "protocol": "usenet",
                    "release_id": "rel-slow-ok", "release_title": "Dune.Part.Two.2024.1080p",
                    "download_url": f"http://127.0.0.1:{nzb_port}/slow.nzb",
                }, hdrs)
                assert c == 202
                done = poll_download(yarrr_url, hdrs, dl["id"], {"completed"}, fail_on={"failed", "blocklisted"})
                assert done["recovery_attempts"] == 0
                results["slow_progress"] = {"status": done["status"], "recovery_attempts": done["recovery_attempts"]}
            finally:
                nzb_srv.shutdown()
        finally:
            stop_proc(proc)
            suite.close()

    # 5C: ADV-23 Wedged NNTP socket aborts within bounded deadline -> backoff -> recovers to completed
    with tempfile.TemporaryDirectory(prefix="yarrr-j05c-") as tmp_s:
        tmp = Path(tmp_s)
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir, nntp_wedge_first_n=1)
        proc = None
        try:
            movies_root = tmp / "movies"
            movies_root.mkdir()
            port = twins.free_port()
            yarrr_url = f"http://127.0.0.1:{port}"
            cfg_path = write_standard_config(tmp, port, tmp / "yarrr.sqlite", suite.base_url, suite.nntp.port)
            env = make_env("judge-key-05c")
            proc = subprocess.Popen(
                wrap_program_cmd(program, ["serve", f"--config={cfg_path}", "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready(f"{yarrr_url}/healthz", proc)
            hdrs = {"X-Api-Key": "judge-key-05c"}
            http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-m", "media_type": "movie", "path": str(movies_root)}, hdrs)
            _, d2, _, _ = http_req("POST", f"{yarrr_url}/api/v1/media", {"media_type": "movie", "tmdb_id": 693134, "root_folder_id": "rf-m"}, hdrs)
            c, dl, _, _ = http_req("POST", f"{yarrr_url}/api/v1/downloads", {
                "media_item_id": d2["id"], "protocol": "usenet",
                "release_id": "nzb-wedged-recover", "release_title": "Dune.Part.Two.2024.1080p",
                "download_url": f"{suite.base_url}/indexers/nzb/nzbgeek-dune2-1080p.nzb",
            }, hdrs)
            assert c == 202
            # Wait up to 150s (45s NNTP read deadline + 30s backoff + retry)
            done = poll_download(yarrr_url, hdrs, dl["id"], {"completed"}, fail_on={"blocklisted"}, timeout_s=150.0)
            assert done["recovery_attempts"] >= 1, f"ADV-23 wedged NNTP did not record recovery_attempts: {done}"
            _, hz, _, _ = http_req("GET", f"{yarrr_url}/healthz")
            assert hz["usenet"]["active_connections"] == 0, f"ADV-23 leaked NNTP connections: {hz}"
            assert suite.nntp.wedged_count >= 1, f"ADV-23 NNTP twin did not observe wedged attempt"
            results["wedged_nntp_recovery"] = {"recovery_attempts": done["recovery_attempts"], "wedged_attempts": suite.nntp.wedged_count}
        finally:
            stop_proc(proc)
            suite.close()

    # 5D: ADV-23 AirVPN fail-closed paused_vpn_down (VPN-01) + active BT durable worker lease & heartbeat
    with tempfile.TemporaryDirectory(prefix="yarrr-j05d-") as tmp_s:
        tmp = Path(tmp_s)
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir)
        proc = None
        try:
            db_path = tmp / "yarrr.sqlite"
            port = twins.free_port()
            yarrr_url = f"http://127.0.0.1:{port}"
            # Non-twin-mode with airvpn enabled & NO wg config -> AirVPN stays disconnected -> fail-closed!
            cfg_path = write_standard_config(tmp, port, db_path, suite.base_url, suite.nntp.port, airvpn_enabled=True, wg_path="", enable_usenet=False)
            env = make_env("judge-key-05d")
            proc = subprocess.Popen(
                wrap_program_cmd(program, ["serve", f"--config={cfg_path}"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            hz = wait_ready(f"{yarrr_url}/healthz", proc)
            assert hz["status"] == "degraded" and hz["airvpn"]["bittorrent_allowed"] is False, f"VPN-01 fail-closed not degraded: {hz}"
            hdrs = {"X-Api-Key": "judge-key-05d"}
            # Dead tracker torrent (no peers)
            no_peer_tor = tmp / "nopeer.torrent"
            no_peer_tor.write_bytes(twins.bencode({
                "announce": f"http://127.0.0.1:{twins.free_port()}/announce",
                "info": {"name": "NoPeer.2024.mkv", "length": 16384, "piece length": 16384, "pieces": hashlib.sha1(b"x" * 16384).digest()},
            }))
            c, dl_bt, _, _ = http_req("POST", f"{yarrr_url}/api/v1/downloads", {
                "protocol": "bittorrent", "release_id": "bt-vpn-down",
                "release_title": "NoPeer.2024.1080p",
                "download_url": f"file://{no_peer_tor}",
            }, hdrs)
            assert c == 202
            paused = poll_download(yarrr_url, hdrs, dl_bt["id"], {"paused_vpn_down"}, timeout_s=15.0)
            assert paused["recovery_attempts"] == 0
            stop_proc(proc)

            # Now restart with --twin-mode (AirVPN up via loopback) serving the no-peer torrent over HTTP -> active lease + heartbeat persisted!
            class TorHandler(http.server.BaseHTTPRequestHandler):
                def do_GET(self):
                    self.send_response(200)
                    self.send_header("Content-Type", "application/x-bittorrent")
                    self.end_headers()
                    self.wfile.write(no_peer_tor.read_bytes())

                def log_message(self, fmt, *a):
                    pass

            tor_port = twins.free_port()
            tor_srv = http.server.HTTPServer(("127.0.0.1", tor_port), TorHandler)
            threading.Thread(target=tor_srv.serve_forever, daemon=True).start()
            try:
                conn = sqlite3.connect(str(db_path))
                conn.execute("UPDATE downloads SET download_url = ? WHERE id = ?", (f"http://127.0.0.1:{tor_port}/nopeer.torrent", dl_bt["id"]))
                conn.commit()
                conn.close()
                proc = subprocess.Popen(
                    wrap_program_cmd(program, ["serve", f"--config={cfg_path}", "--twin-mode"]),
                    env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
                )
                wait_ready(f"{yarrr_url}/healthz", proc)
                deadline = time.monotonic() + 20.0
                active_ok = False
                while time.monotonic() < deadline:
                    _, hz2, _, _ = http_req("GET", f"{yarrr_url}/healthz")
                    conn = sqlite3.connect(str(db_path))
                    row = conn.execute("SELECT status, worker_lease_id, heartbeat_at FROM downloads WHERE id = ?", (dl_bt["id"],)).fetchone()
                    conn.close()
                    if row and row[0] in ("fetching_metadata", "downloading") and row[1] and row[2] and (hz2.get("recovery") or {}).get("active_leases", 0) >= 1:
                        active_ok = True
                        break
                    time.sleep(0.25)
                assert active_ok, "ADV-23 active BT job did not persist worker_lease_id + heartbeat_at + /healthz active_leases >= 1"
                results["vpn_fail_closed_and_bt_lease"] = "PASS"
            finally:
                tor_srv.shutdown()
        finally:
            stop_proc(proc)
            suite.close()

    return {"status": "PASS", "check": "check_05_crash_recovery_adv22_adv23", "details": results}


CHECKS = {
    "check_01_interface_auth_mcp_cli": check_01_interface_auth_mcp_cli,
    "check_02_catalog_naming_profiles_adv": check_02_catalog_naming_profiles_adv,
    "check_03_usenet_unpack_failover_adv": check_03_usenet_unpack_failover_adv,
    "check_04_bt_airvpn_recycle_subtitles_sync": check_04_bt_airvpn_recycle_subtitles_sync,
    "check_05_crash_recovery_adv22_adv23": check_05_crash_recovery_adv22_adv23,
}


def main() -> int:
    ap = argparse.ArgumentParser(description="Independent External Black-Box Oracle for Yarrr Rebuild")
    ap.add_argument("--program", default="program/run", help="Path to rebuilt (or baseline wrapper) executable")
    ap.add_argument("--spec-root", default=".", help="Root containing .spec/ contracts, seeds, and fixtures")
    ap.add_argument("--check", default="all", choices=["all", *CHECKS.keys()])
    args = ap.parse_args()

    prog = Path(args.program)
    if not prog.is_file() or not os.access(prog, os.X_OK):
        print(json.dumps({"status": "FAIL", "error": f"program not found or not executable: {args.program}"}), file=sys.stderr)
        return 1

    spec_root = Path(args.spec_root).resolve()
    to_run = list(CHECKS.keys()) if args.check == "all" else [args.check]
    summary = {}
    for name in to_run:
        try:
            summary[name] = CHECKS[name](str(prog.resolve()), spec_root)
        except Exception as exc:
            import traceback
            print(json.dumps({"status": "FAIL", "check": name, "error": str(exc), "trace": traceback.format_exc().splitlines()[-4:]}, indent=2), file=sys.stderr)
            return 1

    print(json.dumps({"status": "PASS", "checks": summary}, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
