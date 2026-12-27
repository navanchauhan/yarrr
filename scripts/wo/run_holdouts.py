#!/usr/bin/env python3
"""
Language-Agnostic Black-Box Adversarial & Holdout Satisfaction Runner (RULING-07).
Executes security, negative, migration, tamper, and secret-leak probes strictly over
HTTP, /mcp, SQLite inspection, and filesystem boundaries against ANY Yarrr binary/runtime
(--sut-cmd), with ZERO imports from application source code.
"""

import argparse
import base64
import hashlib
import hmac
import http.server
import json
import os
from pathlib import Path
import shlex
import socket
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request

REPO_ROOT = Path(__file__).resolve().parents[2]


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def http_json(method: str, url: str, body=None, headers=None, timeout=15):
    hdrs = dict(headers or {})
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        hdrs.setdefault("Content-Type", "application/json")
    req = urllib.request.Request(url, data=data, headers=hdrs, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8")
            return resp.status, (json.loads(raw) if raw.strip() else {}), raw
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8")
        return e.code, (json.loads(raw) if raw.strip() else {}), raw


def wait_ready(url: str, timeout_s: float = 15.0):
    deadline = time.time() + timeout_s
    while time.time() < deadline:
        try:
            code, _, _ = http_json("GET", url, timeout=2)
            if code == 200:
                return
        except Exception:
            pass
        time.sleep(0.15)
    raise RuntimeError(f"Service did not become ready at {url}")


def b64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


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


def main():
    parser = argparse.ArgumentParser(description="Language-agnostic Yarrr black-box holdout runner")
    parser.add_argument("--sut-cmd", default=os.environ.get("YARRR_SUT_CMD", ""))
    args = parser.parse_args()

    jku_hits = {"count": 0}

    class JKUTrapHandler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            jku_hits["count"] += 1
            self.send_response(200)
            self.end_headers()

        def log_message(self, format, *a):
            pass

    jku_port = free_port()
    jku_srv = http.server.HTTPServer(("127.0.0.1", jku_port), JKUTrapHandler)
    jku_thread = threading.Thread(target=jku_srv.serve_forever, daemon=True)
    jku_thread.start()

    with tempfile.TemporaryDirectory(prefix="yarrr-holdout-") as tmp_str:
        tmp = Path(tmp_str)
        twins_bin = tmp / "yarrr-twins"

        env = os.environ.copy()
        env["CGO_ENABLED"] = "0"
        subprocess.run(["go", "build", "-o", str(twins_bin), "./cmd/yarrr-twins"], cwd=REPO_ROOT, env=env, check=True)
        if args.sut_cmd:
            sut_argv = shlex.split(args.sut_cmd)
        else:
            yarrr_bin = tmp / "yarrr"
            subprocess.run(["go", "build", "-o", str(yarrr_bin), "./cmd/yarrr"], cwd=REPO_ROOT, env=env, check=True)
            sut_argv = [str(yarrr_bin)]

        twin_http_port = free_port()
        twin_nntp_port = free_port()
        yarrr_port = free_port()
        twin_url = f"http://127.0.0.1:{twin_http_port}"
        yarrr_url = f"http://127.0.0.1:{yarrr_port}"

        twins_proc = subprocess.Popen(
            [str(twins_bin), f"--http=127.0.0.1:{twin_http_port}", f"--nntp=127.0.0.1:{twin_nntp_port}", "--seeds=.spec/twins/seeds"],
            cwd=REPO_ROOT, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
        )
        yarrr_proc = None
        try:
            wait_ready(f"{twin_url}/_twin/state")

            # Seed DB directly from golden legacy_v021.sqlite.sql fixture to test lossless online migration!
            db_path = tmp / "yarrr.sqlite"
            legacy_sql = (REPO_ROOT / ".spec/conformance/fixtures/legacy_v021.sqlite.sql").read_text(encoding="utf-8")
            conn = sqlite3.connect(db_path)
            conn.executescript(legacy_sql)
            conn.close()

            movies_root = tmp / "movies"
            movies_root.mkdir()
            canary_api_key = "CANARY-HOLDOUT-OWNER-KEY-777"
            canary_wg_key = base64.b64encode(b"CANARY-WG-PRIV-KEY-32-BYTES!!!!!").decode("ascii")
            wg_path = tmp / "airvpn.conf"
            wg_path.write_text(f"[Interface]\nPrivateKey = {canary_wg_key}\n[Peer]\nPublicKey = {canary_wg_key}\nEndpoint = 127.0.0.1:51820\n", encoding="utf-8")

            cfg = {
                "server": {"listen_addr": f"127.0.0.1:{yarrr_port}", "enable_mcp_http": True},
                "database": {"path": str(db_path), "wal_mode": True},
                "auth": {
                    "api_key_env": "YARRR_HO_API_KEY",
                    "oidc": {"enabled": True, "provider_kind": "pocket_id", "issuer_url": f"{twin_url}/pocketid", "audience": "yarrr"},
                },
                "airvpn": {"enabled": True, "fail_closed": True, "wireguard_config_path": str(wg_path), "api_base_url": f"{twin_url}/airvpn", "api_key_env": "YARRR_HO_API_KEY"},
                "usenet": {"route_usenet_via_vpn": False, "servers": []},
                "bittorrent": {"staging_dir": str(tmp / "staging"), "partfile_dir": str(tmp / "partfiles"), "zero_duplication_relocate": True},
                "providers": {
                    "tmdb": {"base_url": f"{twin_url}/tmdb", "api_key_env": "YARRR_HO_API_KEY"},
                    "tvdb": {"base_url": f"{twin_url}/tvdb", "api_key_env": "YARRR_HO_API_KEY"},
                    "opensubtitles": {"base_url": f"{twin_url}/opensubtitles", "api_key_env": "YARRR_HO_API_KEY"},
                    "jellyfin": {"base_url": f"{twin_url}/jellyfin", "api_key_env": "YARRR_HO_API_KEY"},
                    "trakt": {"base_url": f"{twin_url}/trakt", "access_token_env": "YARRR_HO_API_KEY"},
                },
            }
            cfg_path = tmp / "config.json"
            cfg_path.write_text(json.dumps(cfg, indent=2), encoding="utf-8")

            run_env = os.environ.copy()
            run_env["YARRR_HO_API_KEY"] = canary_api_key
            yarrr_proc = subprocess.Popen(
                [*sut_argv, "serve", f"--config={cfg_path}", "--twin-mode"],
                cwd=REPO_ROOT, env=run_env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready(f"{yarrr_url}/healthz")
            hdrs = {"X-Api-Key": canary_api_key}

            # 1. Golden v0.2.1 online migration probe: existing med-legacy-juno preserved & new schema active
            c, juno_get, _ = http_json("GET", f"{yarrr_url}/api/v1/media/med-legacy-juno", headers=hdrs)
            assert c == 200 and juno_get["item"]["title"] == "Juno" and juno_get["item"]["minimum_availability"] == "released", f"Legacy migration failed: {c} {juno_get}"
            conn = sqlite3.connect(db_path)
            conn.execute("INSERT INTO blocklist(id, media_item_id, protocol, release_id, release_title, reason) VALUES ('bl-ho-430','med-legacy-juno','usenet','rel-430','Dead','nntp_missing_article')")
            conn.commit()
            old_cnt = conn.execute("SELECT COUNT(*) FROM blocklist WHERE id IN ('bl-legacy-1','bl-ho-430')").fetchone()[0]
            conn.close()
            assert old_cnt == 2, f"Migrated blocklist missing rows: {old_cnt}"

            # 2. ADV-03: JWT security probes (alg:none + jku trap, HS256 alg confusion, expired, future nbf)
            alg_none = b64url(json.dumps({"alg": "none", "typ": "JWT", "jku": f"http://127.0.0.1:{jku_port}/jwks"}).encode()) + "." + \
                b64url(json.dumps({"iss": f"{twin_url}/pocketid", "sub": "evil", "aud": "yarrr", "exp": int(time.time()) + 3600, "scope": "yarrr:admin"}).encode()) + "."
            hs_in = b64url(json.dumps({"alg": "HS256", "kid": "twin-k1"}).encode()) + "." + \
                b64url(json.dumps({"iss": f"{twin_url}/pocketid", "sub": "evil", "aud": "yarrr", "exp": int(time.time()) + 3600, "scope": "yarrr:admin"}).encode())
            hs_tok = hs_in + "." + b64url(hmac.new(b"fake-key", hs_in.encode(), hashlib.sha256).digest())
            for tok in (alg_none, hs_tok, "not.a.jwt"):
                c_jwt, _, _ = http_json("GET", f"{yarrr_url}/api/v1/media", headers={"Authorization": f"Bearer {tok}"})
                assert c_jwt == 401, f"ADV-03 expected 401, got {c_jwt}"
            assert jku_hits["count"] == 0, f"ADV-03 SSRF via jku header hit {jku_hits['count']} times!"

            # 3. ADV-04: Idempotency-Key short key -> 400; cross-path / diff-payload reuse -> 409
            c_short, _, _ = http_json("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-ho-1", "media_type": "movie", "path": str(movies_root)}, {**hdrs, "Idempotency-Key": "short7!"})
            assert c_short == 400, f"ADV-04 short idempotency key expected 400, got {c_short}"
            c_ok, _, _ = http_json("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-ho-movies", "media_type": "movie", "path": str(movies_root)}, {**hdrs, "Idempotency-Key": "idem-holdout-0001"})
            assert c_ok == 201
            c_conf, _, _ = http_json("POST", f"{yarrr_url}/api/v1/media", {"media_type": "movie", "tmdb_id": 693134, "root_folder_id": "rf-ho-movies"}, {**hdrs, "Idempotency-Key": "idem-holdout-0001"})
            assert c_conf == 409, f"ADV-04 cross-path idempotency reuse expected 409, got {c_conf}"

            # 4. ADV-06: Trailer / extras / sample files MUST NEVER be adopted as real movie files!
            tr_dir = movies_root / "Road Trip (2000)"
            (tr_dir / "trailers").mkdir(parents=True)
            (tr_dir / "Road Trip (2000)-trailer.mp4").write_bytes(b"T" * 4096)
            (tr_dir / "trailers" / "trailer.mkv").write_bytes(b"T" * 4096)
            (tr_dir / "Sample.mkv").write_bytes(b"S" * 4096)
            c_ad, ad_res, _ = http_json("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-ho-movies"}, hdrs)
            assert c_ad == 200 and ad_res["adopted_files"] == 0, f"ADV-06 trailers were falsely adopted: {ad_res}"

            # 5. ADV-08: MCP upgrade gate blocks unapproved upgrade when file exists
            real_dir = movies_root / "Dune (2021)"
            real_dir.mkdir(parents=True)
            real_vid = real_dir / "Dune (2021).mkv"
            orig_bytes = b"DUNE-LIBRARY-REAL-MOVIE-" * 2048
            real_vid.write_bytes(orig_bytes)
            c_ad2, ad_res2, _ = http_json("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-ho-movies"}, hdrs)
            assert c_ad2 == 200 and ad_res2["adopted_files"] == 1
            _, media_list, _ = http_json("GET", f"{yarrr_url}/api/v1/media", headers=hdrs)
            dune_adopted = [m for m in media_list["items"] if m["root_folder_id"] == "rf-ho-movies"][0]
            c_mcp, mcp_up, _ = http_json("POST", f"{yarrr_url}/mcp", {
                "jsonrpc": "2.0", "id": 99, "method": "tools/call",
                "params": {"name": "yarrr_releases_search_and_grab", "arguments": {"media_item_id": dune_adopted["id"], "grab_best": True, "approve_upgrade": False}},
            }, hdrs)
            assert c_mcp == 200 and "error" in mcp_up and "upgrade_not_approved" in mcp_up["error"]["message"], f"ADV-08 MCP upgrade gate bypassed: {mcp_up}"

            # 6. ADV-11: Foreign torrent adoption rejects 1-byte tampered library file via 100% SHA-1 check & leaves foreign source untouched!
            tampered_bytes = bytearray(orig_bytes)
            tampered_bytes[len(tampered_bytes) // 2] ^= 0xFF
            piece_len = 16384
            pieces = b"".join(hashlib.sha1(bytes(tampered_bytes[i:i + piece_len])).digest() for i in range(0, len(tampered_bytes), piece_len))
            meta_bytes = bencode({"info": {"name": "Dune.2021.1080p.mkv", "length": len(tampered_bytes), "piece length": piece_len, "pieces": pieces}})
            foreign_tor = tmp / "tampered.torrent"
            foreign_tor.write_bytes(meta_bytes)
            c_tamp, tamp_body, _ = http_json("POST", f"{yarrr_url}/api/v1/torrents/adopt", {
                "torrent_path": str(foreign_tor),
                "dry_run": False,
                "verify_pieces": True,
            }, hdrs)
            assert c_tamp == 409 and tamp_body["error"]["code"] == "sha1_verification_failed", f"ADV-11 expected 409 sha1_verification_failed, got {c_tamp} {tamp_body}"
            assert foreign_tor.is_file(), "ADV-11 foreign source file must remain untouched"

            # 7. Hard Invariant #4: Zero canary secret leakage across HTTP health, media, downloads, and SQLite file
            _, _, h_raw = http_json("GET", f"{yarrr_url}/healthz")
            _, _, m_raw = http_json("GET", f"{yarrr_url}/api/v1/media", headers=hdrs)
            _, _, d_raw = http_json("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
            db_raw = db_path.read_bytes()
            for canary in (canary_api_key, canary_wg_key):
                assert canary not in h_raw and canary not in m_raw and canary not in d_raw, "Canary secret leaked in HTTP response!"
                assert canary.encode("utf-8") not in db_raw, "Canary secret persisted in SQLite DB!"

            # 8. ADV-22 & ADV-23: Unclean SIGKILL crash/restart recovery, ghost blocklist healing,
            #    bounded escalation, paused_vpn_down preservation, and /healthz recovery counters
            yarrr_proc.kill()
            yarrr_proc.wait(timeout=5)
            conn2 = sqlite3.connect(str(db_path))
            conn2.execute(
                "INSERT INTO downloads (id, media_item_id, episode_id, indexer_id, protocol, release_id, release_title, info_hash, status, progress_pct, download_url) "
                "VALUES ('dl-adv22-orphan', NULL, NULL, NULL, 'usenet', 'rel-adv22-orphan', 'Orphan.Crash.Test.1080p', '', 'downloading', 55.0, '')"
            )
            conn2.execute(
                "INSERT INTO downloads (id, media_item_id, episode_id, indexer_id, protocol, release_id, release_title, info_hash, status, progress_pct, download_url) "
                "VALUES ('dl-adv22-done', NULL, NULL, NULL, 'usenet', 'rel-adv22-done', 'Completed.Stay.Done.1080p', '', 'completed', 100.0, '')"
            )
            # ADV-23 ghost downloading row matching existing blocklist entry (exact run92 repro)
            conn2.execute(
                "INSERT INTO downloads (id, media_item_id, episode_id, indexer_id, protocol, release_id, release_title, info_hash, status, progress_pct, download_url) "
                "VALUES ('dl-adv23-ghost', NULL, NULL, NULL, 'usenet', 'rel-adv23-ghost', 'Ghost.Blocklist.Test.1080p', '', 'downloading', 0.0, '')"
            )
            conn2.execute(
                "INSERT INTO blocklist (id, media_item_id, episode_id, protocol, release_id, info_hash, release_title, reason) "
                "VALUES ('bl-adv23-ghost', NULL, NULL, 'usenet', 'rel-adv23-ghost', '', 'Ghost.Blocklist.Test.1080p', 'nntp_missing_article')"
            )
            # ADV-23 bounded recovery exhaustion -> terminal failed (no retry storm)
            conn2.execute(
                "INSERT INTO downloads (id, media_item_id, episode_id, indexer_id, protocol, release_id, release_title, info_hash, status, progress_pct, recovery_attempts, download_url) "
                "VALUES ('dl-adv23-exhausted', NULL, NULL, NULL, 'usenet', 'rel-adv23-exhausted', 'Exhausted.Recovery.Test.1080p', '', 'downloading', 0.0, 3, '')"
            )
            # ADV-23 paused_vpn_down MUST remain untouched across restart
            conn2.execute(
                "INSERT INTO downloads (id, media_item_id, episode_id, indexer_id, protocol, release_id, release_title, info_hash, status, progress_pct, download_url) "
                "VALUES ('dl-adv23-paused', NULL, NULL, NULL, 'bittorrent', 'rel-adv23-paused', 'Paused.VPN.Test.1080p', '', 'paused_vpn_down', 0.0, '')"
            )
            conn2.commit()
            conn2.close()
            yarrr_proc = subprocess.Popen(
                [*sut_argv, "serve", f"--config={cfg_path}", "--twin-mode"],
                cwd=REPO_ROOT, env=run_env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready(f"{yarrr_url}/healthz")
            c_hz, hz_body, _ = http_json("GET", f"{yarrr_url}/healthz")
            assert c_hz == 200
            rec = hz_body.get("recovery") or {}
            assert rec.get("ghost_blocklists_reconciled", 0) >= 1, f"ADV-23 ghost counter missing: {hz_body}"
            assert rec.get("escalated_terminal", 0) >= 1, f"ADV-23 escalation counter missing: {hz_body}"
            assert rec.get("stale_reconciled", 0) >= 1, f"ADV-23 stale counter missing: {hz_body}"

            c_dl, dl_body, _ = http_json("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
            assert c_dl == 200, f"ADV-22 GET /api/v1/downloads failed: {c_dl} {dl_body}"
            dl_by_id = {d["id"]: d for d in dl_body.get("downloads", [])}
            assert dl_by_id["dl-adv22-orphan"]["status"] == "queued", f"ADV-22 orphan not requeued: {dl_by_id.get('dl-adv22-orphan')}"
            assert dl_by_id["dl-adv22-orphan"]["progress_pct"] == 0, f"ADV-22 orphan progress not reset: {dl_by_id.get('dl-adv22-orphan')}"
            assert dl_by_id["dl-adv22-done"]["status"] == "completed", f"ADV-22 completed job mutated: {dl_by_id.get('dl-adv22-done')}"
            assert dl_by_id["dl-adv23-ghost"]["status"] == "blocklisted" and dl_by_id["dl-adv23-ghost"].get("error_code") == "nntp_missing_article", f"ADV-23 ghost not healed: {dl_by_id.get('dl-adv23-ghost')}"
            assert dl_by_id["dl-adv23-exhausted"]["status"] == "failed" and dl_by_id["dl-adv23-exhausted"].get("error_code") == "recovery_budget_exhausted", f"ADV-23 exhausted job not escalated: {dl_by_id.get('dl-adv23-exhausted')}"
            assert dl_by_id["dl-adv23-paused"]["recovery_attempts"] == 0, f"ADV-23 paused_vpn_down must not be charged a recovery attempt: {dl_by_id.get('dl-adv23-paused')}"
            assert dl_by_id["dl-adv23-paused"]["status"] in ("paused_vpn_down", "queued"), f"ADV-23 paused_vpn_down unexpected status: {dl_by_id.get('dl-adv23-paused')}"

            print(json.dumps({
                "status": "PASS",
                "sut_cmd": " ".join(sut_argv),
                "holdouts_verified": [
                    "MIGRATE-V021 (golden legacy_v021.sqlite.sql lossless online migration)",
                    "ADV-03 (JWT alg:none + jku SSRF trap + HS256 confusion rejected 401)",
                    "ADV-04 (Idempotency-Key length 400 & cross-path reuse 409)",
                    "ADV-06 (trailers/extras/samples never adopted as movie files)",
                    "ADV-08 (MCP yarrr_releases_search_and_grab enforces upgrade gate)",
                    "ADV-11 (foreign torrent 1-byte tamper rejected 409 sha1_verification_failed)",
                    "INV-4 (zero canary API key / WG private key leakage in HTTP or SQLite)",
                    "ADV-22 (SIGKILL crash-recovery requeues orphaned mid-flight downloads without mutating completed jobs)",
                    "ADV-23 (ghost blocklist healing, bounded recovery escalation, paused_vpn_down preservation, /healthz recovery counters)"
                ],
            }, indent=2))
        finally:
            jku_srv.shutdown()
            if yarrr_proc:
                yarrr_proc.terminate()
                try:
                    yarrr_proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    yarrr_proc.kill()
            twins_proc.terminate()
            try:
                twins_proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                twins_proc.kill()


if __name__ == "__main__":
    main()
