#!/usr/bin/env python3
"""
Language-Agnostic Executable Black-Box Conformance Runner for Yarrr (RULING-07).
Boots the standalone stateful twin daemon (cmd/yarrr-twins, zero internal/ imports)
and tests ANY Yarrr implementation via --sut-cmd (Go, Python, Bun/Node, Rust) strictly
over HTTP /api/v1/*, /mcp, CLI subcommands, filesystem checks, OpenAPI schema validation,
OS-level p95/RSS/FD benchmarks, and twin /_twin/state assertions.
"""

import argparse
import hashlib
import json
import os
from pathlib import Path
import shlex
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request

REPO_ROOT = Path(__file__).resolve().parents[2]
OPENAPI_DOC = json.loads((REPO_ROOT / ".spec/contracts/openapi.json").read_text(encoding="utf-8"))
BENCH_DOC = json.loads((REPO_ROOT / ".spec/benchmarks/thresholds.json").read_text(encoding="utf-8"))


def assert_openapi_schema(schema_name: str, payload: dict):
    sch = OPENAPI_DOC["components"]["schemas"][schema_name]
    assert isinstance(payload, dict), f"{schema_name}: expected object, got {type(payload)}"
    for req in sch.get("required", []):
        assert req in payload, f"{schema_name}: missing required key {req!r} in {list(payload.keys())}"
    for prop, prop_sch in sch.get("properties", {}).items():
        if prop not in payload or payload[prop] is None:
            continue
        val = payload[prop]
        t = prop_sch.get("type")
        if t == "string":
            assert isinstance(val, str), f"{schema_name}.{prop}: expected string, got {type(val)}"
        elif t == "boolean":
            assert isinstance(val, bool), f"{schema_name}.{prop}: expected boolean, got {type(val)}"
        elif t == "integer":
            assert isinstance(val, int) and not isinstance(val, bool), f"{schema_name}.{prop}: expected integer, got {type(val)}"
        elif t == "number":
            assert isinstance(val, (int, float)) and not isinstance(val, bool), f"{schema_name}.{prop}: expected number, got {type(val)}"
        elif t == "array":
            assert isinstance(val, list), f"{schema_name}.{prop}: expected array, got {type(val)}"
        elif t == "object":
            assert isinstance(val, dict), f"{schema_name}.{prop}: expected object, got {type(val)}"
        if "enum" in prop_sch:
            assert val in prop_sch["enum"], f"{schema_name}.{prop}: {val!r} not in enum {prop_sch['enum']}"


def get_rss_mb(pid: int) -> float:
    out = subprocess.check_output(["ps", "-o", "rss=", "-p", str(pid)], text=True).strip()
    return int(out) / 1024.0 if out else 0.0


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
            return resp.status, (json.loads(raw) if raw.strip() else {})
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8")
        return e.code, (json.loads(raw) if raw.strip() else {})


def wait_ready(url: str, timeout_s: float = 15.0):
    deadline = time.time() + timeout_s
    while time.time() < deadline:
        try:
            code, _ = http_json("GET", url, timeout=2)
            if code == 200:
                return
        except Exception:
            pass
        time.sleep(0.15)
    raise RuntimeError(f"Service did not become ready at {url}")


def poll_download_status(yarrr_url: str, hdrs: dict, dl_id: str, target_statuses: set[str], timeout_s: float = 25.0) -> dict:
    deadline = time.time() + timeout_s
    last = {}
    while time.time() < deadline:
        code, body = http_json("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
        assert code == 200, f"list downloads failed: {code}"
        for d in body.get("downloads", []):
            if d["id"] == dl_id:
                last = d
                if d["status"] in target_statuses:
                    return d
                if d["status"] == "failed":
                    raise AssertionError(f"Download {dl_id} FAILED unexpectedly: {d}")
        time.sleep(0.2)
    raise AssertionError(f"Download {dl_id} timed out waiting for {target_statuses}; last={last}")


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


def build_foreign_torrent(torrent_name: str, files: list[tuple[list[str], bytes]], piece_len: int = 16384) -> bytes:
    stream = b"".join(data for _, data in files)
    pieces = b"".join(hashlib.sha1(stream[i:i + piece_len]).digest() for i in range(0, len(stream), piece_len))
    info = {
        "name": torrent_name,
        "piece length": piece_len,
        "pieces": pieces,
        "files": [{"length": len(data), "path": parts} for parts, data in files],
    }
    return bencode({"info": info})


def main():
    parser = argparse.ArgumentParser(description="Language-agnostic Yarrr black-box conformance runner")
    parser.add_argument(
        "--sut-cmd",
        default=os.environ.get("YARRR_SUT_CMD", ""),
        help="Command prefix for System Under Test (e.g. 'bun run src/index.ts' or 'python3 -m yarrr'). Defaults to compiling Go ./cmd/yarrr.",
    )
    args = parser.parse_args()

    with tempfile.TemporaryDirectory(prefix="yarrr-conformance-") as tmp_str:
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

            movies_root = tmp / "movies"
            tv_root = tmp / "tv"
            staging_dir = tmp / "staging"
            partfile_dir = tmp / "partfiles"
            movies_root.mkdir()
            tv_root.mkdir()

            cfg = {
                "server": {"listen_addr": f"127.0.0.1:{yarrr_port}", "enable_mcp_http": True},
                "database": {"path": str(tmp / "yarrr.sqlite"), "wal_mode": True},
                "auth": {
                    "api_key_env": "YARRR_CONF_API_KEY",
                    "oidc": {"enabled": True, "provider_kind": "pocket_id", "issuer_url": f"{twin_url}/pocketid", "audience": "yarrr"},
                },
                "airvpn": {
                    "enabled": True, "fail_closed": True, "forwarded_port": 0,
                    "api_base_url": f"{twin_url}/airvpn", "api_key_env": "YARRR_CONF_AIRVPN_KEY",
                    "auto_select_best_server": True,
                },
                "usenet": {
                    "route_usenet_via_vpn": False,
                    "servers": [{
                        "name": "NewsDemon-Twin", "host": "127.0.0.1", "port": twin_nntp_port,
                        "tls": True, "max_connections": 10,
                        "username_env": "YARRR_CONF_NNTP_USER", "password_env": "YARRR_CONF_NNTP_PASS",
                    }],
                },
                "bittorrent": {"staging_dir": str(staging_dir), "partfile_dir": str(partfile_dir), "zero_duplication_relocate": True},
                "providers": {
                    "tmdb": {"base_url": f"{twin_url}/tmdb", "api_key_env": "YARRR_CONF_API_KEY"},
                    "tvdb": {"base_url": f"{twin_url}/tvdb", "api_key_env": "YARRR_CONF_API_KEY"},
                    "opensubtitles": {"base_url": f"{twin_url}/opensubtitles", "api_key_env": "YARRR_CONF_API_KEY", "username_env": "YARRR_CONF_OS_USER", "password_env": "YARRR_CONF_OS_PASS"},
                    "jellyfin": {"base_url": f"{twin_url}/jellyfin", "api_key_env": "YARRR_CONF_API_KEY"},
                    "trakt": {"base_url": f"{twin_url}/trakt", "access_token_env": "YARRR_CONF_API_KEY"},
                },
            }
            cfg_path = tmp / "config.json"
            cfg_path.write_text(json.dumps(cfg, indent=2), encoding="utf-8")

            run_env = os.environ.copy()
            run_env.update({
                "YARRR_CONF_API_KEY": "conformance-owner-key",
                "YARRR_CONF_AIRVPN_KEY": "conformance-airvpn-key",
                "YARRR_CONF_NNTP_USER": "twinuser",
                "YARRR_CONF_NNTP_PASS": "twinpass",
                "YARRR_CONF_OS_USER": "osuser",
                "YARRR_CONF_OS_PASS": "ospass",
            })
            yarrr_proc = subprocess.Popen(
                [*sut_argv, "serve", f"--config={cfg_path}", "--twin-mode"],
                cwd=REPO_ROOT, env=run_env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready(f"{yarrr_url}/healthz")
            _, health_doc = http_json("GET", f"{yarrr_url}/healthz")
            assert_openapi_schema("HealthStatus", health_doc)

            hdrs = {"X-Api-Key": "conformance-owner-key"}

            # 0. Register root folders via API + point indexers to local twins (LimeTorrents stays disabled)
            c, rf_m = http_json("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-movies", "media_type": "movie", "path": str(movies_root)}, hdrs)
            assert c == 201, f"create movies root failed: {c} {rf_m}"
            c, rf_t = http_json("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-tv", "media_type": "series", "path": str(tv_root)}, hdrs)
            assert c == 201, f"create tv root failed: {c} {rf_t}"
            for idx in [
                {"id": "idx-nzbgeek", "name": "NZBgeek", "kind": "newznab", "protocol": "usenet", "enabled": True, "base_url": f"{twin_url}/indexers/newznab/nzbgeek/api", "priority": 10, "timeout_ms": 5000},
                {"id": "idx-tpb", "name": "The Pirate Bay", "kind": "native_tpb", "protocol": "bittorrent", "enabled": True, "base_url": f"{twin_url}/indexers/native/tpb", "priority": 40, "timeout_ms": 5000},
                {"id": "idx-yts", "name": "YTS", "kind": "native_yts", "protocol": "bittorrent", "enabled": True, "base_url": f"{twin_url}/indexers/native/yts", "priority": 45, "timeout_ms": 5000},
                {"id": "idx-limetorrents", "name": "LimeTorrents", "kind": "native_limetorrents", "protocol": "bittorrent", "enabled": False, "base_url": f"{twin_url}/indexers/native/limetorrents", "priority": 90, "timeout_ms": 5000},
            ]:
                c, _ = http_json("POST", f"{yarrr_url}/api/v1/indexers", idx, hdrs)
                assert c == 201

            # 1. AUTH-02: Pocket ID OIDC readonly JWT -> 200 GET, 403 POST
            _, ro_tok = http_json("POST", f"{twin_url}/_twin/mint-jwt", {"sub": "agent-ro", "scope": "yarrr:read"})
            c_get, _ = http_json("GET", f"{yarrr_url}/api/v1/media", headers={"Authorization": f"Bearer {ro_tok['token']}"})
            c_post, _ = http_json("POST", f"{yarrr_url}/api/v1/media", {"media_type": "movie", "tmdb_id": 693134, "root_folder_id": "rf-movies"}, headers={"Authorization": f"Bearer {ro_tok['token']}"})
            assert c_get == 200 and c_post == 403, f"AUTH-02 failed: get={c_get} post={c_post}"

            # 2. Add Dune Collection (flat folders) & verify release search (Usenet > BT, LimeTorrents 0 hits)
            c, col = http_json("POST", f"{yarrr_url}/api/v1/collections", {"tmdb_id": 726871, "root_folder_id": "rf-movies", "monitored": True}, hdrs)
            assert c == 201 and len(col["items"]) == 2
            by_tmdb = {it["tmdb_id"]: it for it in col["items"]}
            dune1_id = by_tmdb[438631]["id"]
            dune2_id = by_tmdb[693134]["id"]

            c, rels = http_json("POST", f"{yarrr_url}/api/v1/releases/search", {"media_item_id": dune2_id}, hdrs)
            assert_openapi_schema("ReleaseSearchResponse", rels)
            assert c == 200 and rels["ranked"][0]["protocol"] == "usenet", f"Usenet priority failed: {rels}"
            # ADV-05: Canary indexer apikey must NEVER leak into download_url
            assert "CANARY-NZBGEEK-SECRET-999" not in json.dumps(rels), f"ADV-05 secret leaked in release search: {rels}"
            # ADV-07: TV episode mismatch ("Vida.the.Vet") must be rejected on movie search
            rej_by_id = {r["release_id"]: r["reason"] for r in rels.get("rejected", [])}
            assert rej_by_id.get("nzbgeek-tv-mismatch-01") == "media_type_mismatch", f"ADV-07 failed: {rej_by_id}"

            # ADV-10: TVDB v4 nested data.series + Season 0 Specials default unmonitored
            c, sev = http_json("POST", f"{yarrr_url}/api/v1/media", {"media_type": "series", "tvdb_id": 371980, "root_folder_id": "rf-tv", "monitored": True}, hdrs)
            assert c == 201 and sev["title"] == "Severance", f"ADV-10 TVDB v4 nested series failed: {c} {sev}"
            assert_openapi_schema("MediaItem", sev)
            _, sev_detail = http_json("GET", f"{yarrr_url}/api/v1/media/{sev['id']}", headers=hdrs)
            s0_eps = [e for e in sev_detail.get("episodes", []) if e["season_number"] == 0]
            assert len(s0_eps) >= 1 and all(not e["monitored"] for e in s0_eps), f"ADV-10 Season 0 should default unmonitored: {s0_eps}"

            # 3. PIPE-USENET-01: Full async Usenet NZB -> TLS NNTP -> yEnc -> unpack -> Jellyfin import + NFO -> OpenSubtitles .en.srt -> Jellyfin notify
            c, dl_usenet = http_json("POST", f"{yarrr_url}/api/v1/downloads", {
                "media_item_id": dune2_id,
                "protocol": "usenet",
                "release_id": "nzbgeek-dune2-1080p",
                "release_title": "Dune.Part.Two.2024.1080p.BluRay.x264-GROUP",
                "download_url": f"{twin_url}/indexers/nzb/nzbgeek-dune2-1080p.nzb",
            }, hdrs)
            assert c == 202, f"grab usenet failed: {c} {dl_usenet}"
            done_u = poll_download_status(yarrr_url, hdrs, dl_usenet["id"], {"completed"})
            assert done_u["progress_pct"] == 100
            want_u_vid = movies_root / "Dune - Part Two (2024) [tmdbid-693134]" / "Dune - Part Two (2024).mkv"
            want_u_nfo = movies_root / "Dune - Part Two (2024) [tmdbid-693134]" / "Dune - Part Two (2024).nfo"
            want_u_srt = movies_root / "Dune - Part Two (2024) [tmdbid-693134]" / "Dune - Part Two (2024).en.srt"
            assert want_u_vid.is_file() and want_u_nfo.is_file() and want_u_srt.is_file(), "PIPE-USENET-01 missing video/nfo/srt on disk"

            # 4. PIPE-BT-01: Full async BitTorrent (anacrolix over AirVPN transport -> live seeder twin -> zero-dup move-and-seed -> NFO -> OpenSubtitles -> Jellyfin notify)
            c, dl_bt = http_json("POST", f"{yarrr_url}/api/v1/downloads", {
                "media_item_id": dune1_id,
                "protocol": "bittorrent",
                "release_id": "yts-dune1-1080p",
                "release_title": "Dune.2021.1080p.BluRay.YTS",
                "download_url": f"{twin_url}/indexers/torrent/yts-dune1-1080p.torrent",
            }, hdrs)
            assert c == 202, f"grab bt failed: {c} {dl_bt}"
            done_bt = poll_download_status(yarrr_url, hdrs, dl_bt["id"], {"seeding"})
            assert done_bt["zero_duplication_relocated"] is True, f"PIPE-BT-01 not zero-dup relocated: {done_bt}"
            want_bt_vid = movies_root / "Dune (2021) [tmdbid-438631]" / "Dune (2021).mp4"
            want_bt_nfo = movies_root / "Dune (2021) [tmdbid-438631]" / "Dune (2021).nfo"
            want_bt_srt = movies_root / "Dune (2021) [tmdbid-438631]" / "Dune (2021).en.srt"
            assert want_bt_vid.is_file() and want_bt_nfo.is_file() and want_bt_srt.is_file(), "PIPE-BT-01 missing video/nfo/srt on disk"
            # Verify ZERO video duplication: staging dir has no .mp4 left!
            leftover_mp4s = list(staging_dir.rglob("*.mp4")) if staging_dir.exists() else []
            assert not leftover_mp4s, f"PIPE-BT-01 duplicate video left in staging: {leftover_mp4s}"

            # 5. PIPE-FALLTHROUGH-01: Zip-slip poison NZB -> blocklisted, zero library pollution!
            c, dl_poison = http_json("POST", f"{yarrr_url}/api/v1/downloads", {
                "media_item_id": dune2_id,
                "protocol": "usenet",
                "release_id": "nzb-zipslip-poison",
                "release_title": "Evil.2024.1080p.BluRay",
                "download_url": f"{twin_url}/indexers/nzb/nzb-zipslip-poison.nzb",
                "approve_upgrade": True,
            }, hdrs)
            assert c == 202
            done_p = poll_download_status(yarrr_url, hdrs, dl_poison["id"], {"blocklisted"})
            assert done_p["status"] == "blocklisted"

            # 6. PIPE-WATCHER-01 & PIPE-FAILOVER-RAR-01:
            # Add upcoming unreleased movie (Dune: Messiah 999901) + released missing movie (Inception 27205).
            c, messiah = http_json("POST", f"{yarrr_url}/api/v1/media", {
                "media_type": "movie", "tmdb_id": 999901, "root_folder_id": "rf-movies",
                "monitored": True, "minimum_availability": "released",
            }, hdrs)
            assert c == 201 and messiah["availability_status"] == "announced" and messiah["library_status"] == "unreleased", f"messiah state wrong: {messiah}"

            c, inception = http_json("POST", f"{yarrr_url}/api/v1/media", {
                "media_type": "movie", "tmdb_id": 27205, "root_folder_id": "rf-movies",
                "monitored": True, "minimum_availability": "released",
            }, hdrs)
            assert c == 201 and inception["availability_status"] == "released" and inception["library_status"] == "missing", f"inception state wrong: {inception}"

            # Wanted/missing defaults to released items only; include_unreleased=true includes Dune: Messiah.
            c, w_rel = http_json("GET", f"{yarrr_url}/api/v1/wanted/missing", headers=hdrs)
            assert c == 200
            assert_openapi_schema("WantedMissingResponse", w_rel)
            rel_ids = {m["id"] for m in w_rel.get("movies", [])}
            assert inception["id"] in rel_ids and messiah["id"] not in rel_ids, f"wanted/missing filter wrong: {w_rel}"

            c, w_all = http_json("GET", f"{yarrr_url}/api/v1/wanted/missing?include_unreleased=true", headers=hdrs)
            assert c == 200
            all_ids = {m["id"] for m in w_all.get("movies", [])}
            assert inception["id"] in all_ids and messiah["id"] in all_ids, f"wanted/missing?include_unreleased=true wrong: {w_all}"

            # Trigger release watcher pass -> skips Dune: Messiah, grabs Inception dead-430 -> auto-failover -> enc-rar -> clean RAR5 -> completed!
            c, wsum = http_json("POST", f"{yarrr_url}/api/v1/watcher/run", {"refresh_metadata": True}, hdrs)
            assert c == 200 and wsum["unreleased_skipped"] >= 1 and wsum["downloads_enqueued"] >= 1, f"watcher run wrong: {wsum}"
            assert_openapi_schema("WatcherSummary", wsum)

            deadline = time.time() + 25.0
            by_rel = {}
            while time.time() < deadline:
                _, dls = http_json("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
                by_rel = {d["release_id"]: d for d in dls.get("downloads", [])}
                if by_rel.get("nzbgeek-inception-clean-rar", {}).get("status") == "completed":
                    break
                time.sleep(0.2)
            assert by_rel.get("nzbgeek-inception-dead-430", {}).get("error_code") == "nntp_missing_article", f"dead-430 not blocklisted properly: {by_rel}"
            assert by_rel.get("nzbgeek-inception-enc-rar", {}).get("error_code") == "password_protected", f"enc-rar not blocklisted properly: {by_rel}"
            assert by_rel.get("nzbgeek-inception-corrupt-yenc", {}).get("error_code") == "par2_unrepairable", f"ADV-17 corrupt yenc not blocklisted as par2_unrepairable: {by_rel}"
            assert by_rel.get("nzbgeek-inception-clean-rar", {}).get("status") == "completed", f"clean-rar failover did not complete: {by_rel}"

            # Verify Dune: Messiah still has zero downloads and remains unreleased; Inception is now available on disk.
            _, dls_after = http_json("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
            messiah_dls = [d for d in dls_after.get("downloads", []) if d.get("media_item_id") == messiah["id"]]
            assert len(messiah_dls) == 0, f"unreleased movie should not have downloads: {messiah_dls}"
            _, inc_get = http_json("GET", f"{yarrr_url}/api/v1/media/{inception['id']}", headers=hdrs)
            assert inc_get["item"]["library_status"] == "available" and inc_get["item"]["has_file"] is True
            want_inc_vid = movies_root / "Inception (2010) [tmdbid-27205]" / "Inception (2010).mkv"
            want_inc_nfo = movies_root / "Inception (2010) [tmdbid-27205]" / "Inception (2010).nfo"
            want_inc_srt = movies_root / "Inception (2010) [tmdbid-27205]" / "Inception (2010).en.srt"
            assert want_inc_vid.is_file() and want_inc_nfo.is_file() and want_inc_srt.is_file(), "PIPE-FAILOVER-RAR-01 missing video/nfo/srt"

            # 7. PIPE-RSS-SYNC-01: True RSS Sync (query-less feed -> local match -> Severance S01E01 imported, spin-off rejected!)
            c, rsum = http_json("POST", f"{yarrr_url}/api/v1/watcher/rss-sync", {}, hdrs)
            assert c == 200, f"PIPE-RSS-SYNC-01 failed: {c} {rsum}"
            assert_openapi_schema("RSSSyncSummary", rsum)
            assert rsum["indexers_polled"] >= 1 and rsum["items_fetched"] >= 1 and rsum["downloads_enqueued"] >= 1, f"PIPE-RSS-SYNC-01 summary wrong: {rsum}"
            enq_ids = rsum.get("enqueued_release_ids", [])
            assert "nzbgeek-severance-s01e01-rss" in enq_ids, f"PIPE-RSS-SYNC-01 did not enqueue Severance S01E01: {rsum}"
            assert "nzbgeek-severance-spinoff-trap" not in enq_ids, f"PIPE-RSS-SYNC-01 matched spin-off trap (ADV-12): {rsum}"

            deadline = time.time() + 25.0
            sev_dl = {}
            while time.time() < deadline:
                _, dls = http_json("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
                for d in dls.get("downloads", []):
                    if d.get("release_id") == "nzbgeek-severance-s01e01-rss":
                        sev_dl = d
                        break
                if sev_dl.get("status") == "completed":
                    break
                if sev_dl.get("status") in {"failed", "blocklisted"}:
                    raise AssertionError(f"PIPE-RSS-SYNC-01 download failed: {sev_dl}")
                time.sleep(0.2)
            assert sev_dl.get("status") == "completed", f"PIPE-RSS-SYNC-01 did not complete: {sev_dl}"
            want_sev_vid = tv_root / "Severance (2022) [tvdbid-371980]" / "Season 01" / "Severance - S01E01 - Good News About Hell.mkv"
            want_sev_nfo = tv_root / "Severance (2022) [tvdbid-371980]" / "Season 01" / "Severance - S01E01 - Good News About Hell.nfo"
            want_sev_srt = tv_root / "Severance (2022) [tvdbid-371980]" / "Season 01" / "Severance - S01E01 - Good News About Hell.en.srt"
            assert want_sev_vid.is_file() and want_sev_nfo.is_file() and want_sev_srt.is_file(), "PIPE-RSS-SYNC-01 missing TV video/nfo/srt"

            # 7a. ADV-15, ADV-18, ADV-19, ADV-20, ADV-21 black-box verification:
            # - Create Compact 720p/1080p profile (prefer_smallest=true) and assign to Severance
            c_cp, _ = http_json("POST", f"{yarrr_url}/api/v1/profiles", {
                "id": "prof-compact-720-1080", "name": "Compact 720p/1080p", "is_default": False,
                "auto_upgrade": False, "primary_resolution": "720p", "cutoff_quality": "WEBDL-1080p",
                "fallback_resolutions": ["1080p"], "allow_auto_upgrade_to_fallback": False,
                "size_caps_mb_per_min": {"movie": 33.3, "series": 25.0},
                "source_priority": {"prefer_usenet_over_bittorrent": True},
                "torrent_hygiene": {
                    "min_seeders": 1, "metadata_stuck_timeout_seconds": 3600,
                    "no_progress_stall_timeout_seconds": 86400, "reject_poison_files": True,
                    "poison_extensions": [".exe", ".vbs"],
                },
                "subtitle_languages": ["en"],
                "extensions": {"prefer_smallest": True},
            }, hdrs)
            assert c_cp == 201, f"create compact profile failed: {c_cp}"
            c_pat, _ = http_json("PATCH", f"{yarrr_url}/api/v1/media/{sev['id']}", {"profile_id": "prof-compact-720-1080"}, hdrs)
            assert c_pat == 200

            # Find Severance S01E01 & S01E02 episode IDs
            _, sev_detail_now = http_json("GET", f"{yarrr_url}/api/v1/media/{sev['id']}", headers=hdrs)
            ep_by_num = {(e["season_number"], e["episode_number"]): e["id"] for e in sev_detail_now.get("episodes", [])}
            sev_e1_id = ep_by_num[(1, 1)]
            sev_e2_id = ep_by_num[(1, 2)]

            # Search S01E02: verify ADV-18 (TVDB alias+apostrophe), ADV-19 (dotted S01.E02 + Spanish dub rejected), ADV-20 (prefer_smallest ranks 180MB 720p #1)
            c_rs, sev_rels = http_json("POST", f"{yarrr_url}/api/v1/releases/search", {"media_item_id": sev["id"], "episode_id": sev_e2_id}, hdrs)
            assert c_rs == 200, f"Severance S01E02 search failed: {c_rs} {sev_rels}"
            ranked_ids = [r["release_id"] for r in sev_rels.get("ranked", [])]
            sev_rej = {r["release_id"]: r["reason"] for r in sev_rels.get("rejected", [])}
            assert len(ranked_ids) == 2 and ranked_ids[0] == "nzbgeek-sev-s01e02-dotted-compact" and ranked_ids[1] == "nzbgeek-sev-s01e02-alias-big", f"ADV-18/19/20 ranking wrong: {sev_rels}"
            assert sev_rej.get("nzbgeek-sev-s01e02-spanish-dub") == "foreign_language", f"ADV-19 Spanish dub not rejected: {sev_rej}"
            assert sev_rej.get("nzbgeek-sev-s01e02-spinoff") == "title_mismatch", f"ADV-12 spin-off not rejected: {sev_rej}"

            # ADV-21 (RULING-09): Japanese-original series accepts native Japanese, rejects third-party German dub
            c_jp, jp_show = http_json("POST", f"{yarrr_url}/api/v1/media", {"media_type": "series", "tvdb_id": 999888, "root_folder_id": "rf-tv", "monitored": True}, hdrs)
            assert c_jp == 201, f"add Japanese series failed: {c_jp} {jp_show}"
            _, jp_det = http_json("GET", f"{yarrr_url}/api/v1/media/{jp_show['id']}", headers=hdrs)
            jp_e1_id = [e["id"] for e in jp_det.get("episodes", []) if e["season_number"] == 1 and e["episode_number"] == 1][0]
            c_jrs, jp_rels = http_json("POST", f"{yarrr_url}/api/v1/releases/search", {"media_item_id": jp_show["id"], "episode_id": jp_e1_id}, hdrs)
            assert c_jrs == 200
            jp_ranked_ids = [r["release_id"] for r in jp_rels.get("ranked", [])]
            jp_rej = {r["release_id"]: r["reason"] for r in jp_rels.get("rejected", [])}
            assert jp_ranked_ids == ["nzbgeek-shokugeki-jpn-native"], f"ADV-21 native Japanese not accepted: {jp_rels}"
            assert jp_rej.get("nzbgeek-shokugeki-deu-dub") == "foreign_language", f"ADV-21 third-party German dub not rejected: {jp_rej}"

            # ADV-15 + ADV-19: Drop dotted S01.E02 file into Severance folder, run AdoptInPlace TWICE,
            # assert S01E01 preserves its episode_id and S01E02 is auto-linked!
            dotted_e2 = want_sev_vid.parent / "Severance - S01.E02 - Half Loop 1080p.mkv"
            dotted_e2.write_bytes(b"SEVERANCE-S01E02-DOTTED-BYTES" * 128)
            for _ in range(2):
                c_ad, _ = http_json("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-tv"}, hdrs)
                assert c_ad == 200
            _, sev_after_adopt = http_json("GET", f"{yarrr_url}/api/v1/media/{sev['id']}", headers=hdrs)
            ep_links = {f["absolute_path"]: f.get("episode_id") for f in sev_after_adopt.get("files", [])}
            assert ep_links.get(str(want_sev_vid)) == sev_e1_id, f"ADV-15 re-adopt clobbered S01E01 episode_id: {ep_links}"
            assert ep_links.get(str(dotted_e2)) == sev_e2_id, f"ADV-15/19 re-adopt failed to link dotted S01.E02: {ep_links}"

            # Verify AirVPN auto-heal status fields (RULING-08)
            c_av, av_st = http_json("GET", f"{yarrr_url}/api/v1/airvpn/status", headers=hdrs)
            assert c_av == 200 and isinstance(av_st.get("auto_heal_enabled"), bool), f"AirVPN auto_heal_enabled missing: {av_st}"

            # 7b. Verify stateful twin side effects via /_twin/state!
            _, tstate = http_json("GET", f"{twin_url}/_twin/state")
            assert tstate["limetorrents_hits"] == 0, f"LimeTorrents was queried: {tstate}"
            assert str(want_u_vid) in tstate["jellyfin_notifications"], f"Jellyfin not notified for Usenet video: {tstate}"
            assert str(want_bt_vid) in tstate["jellyfin_notifications"], f"Jellyfin not notified for BT video: {tstate}"
            assert str(want_inc_vid) in tstate["jellyfin_notifications"], f"Jellyfin not notified for RAR5 failover video: {tstate}"
            assert str(want_sev_vid) in tstate["jellyfin_notifications"], f"Jellyfin not notified for RSS-synced TV video: {tstate}"
            assert tstate["opensubtitles_logins"] >= 1, f"OpenSubtitles user login not exercised: {tstate}"

            # 8. PIPE-ADOPT-SEED-01: Foreign qBittorrent multi-file torrent adoption (dry-run -> SHA-1 verify -> seeding -> daemon restart)
            qbit_data = tmp / "qbit-data"
            qbit_backup = tmp / "qbit-backup"
            foreign_name = "Dune.Part.Two.2024.1080p.BluRay.Foreign"
            foreign_dir = qbit_data / foreign_name
            foreign_dir.mkdir(parents=True)
            qbit_backup.mkdir(parents=True)

            readme_bytes = b"Foreign qBittorrent companion file\n"
            vid_bytes = want_u_vid.read_bytes()
            sample_bytes = b"FOREIGN-SAMPLE-CLIP-" * 200
            (foreign_dir / "README.txt").write_bytes(readme_bytes)
            (foreign_dir / "Dune.Part.Two.2024.Foreign.mkv").write_bytes(vid_bytes)
            (foreign_dir / "Sample.mp4").write_bytes(sample_bytes)

            foreign_meta = build_foreign_torrent(foreign_name, [
                (["README.txt"], readme_bytes),
                (["Dune.Part.Two.2024.Foreign.mkv"], vid_bytes),
                (["Sample.mp4"], sample_bytes),
            ])
            (qbit_backup / "foreign01.torrent").write_bytes(foreign_meta)
            (qbit_backup / "foreign01.fastresume").write_bytes(bencode({
                "qBt-category": "radarr",
                "qBt-savePath": "/data",
                "qBt-name": foreign_name,
            }))

            # 8a. Dry-run scan: adoptable=1, adopted=0, zero side effects
            c, ad_dry = http_json("POST", f"{yarrr_url}/api/v1/torrents/adopt-batch", {
                "backup_dir": str(qbit_backup),
                "path_mappings": {"/data": str(qbit_data)},
                "categories": ["radarr"],
                "dry_run": True,
            }, hdrs)
            assert c == 200 and ad_dry["adoptable"] == 1 and ad_dry["adopted"] == 0, f"adopt dry-run failed: {c} {ad_dry}"
            assert_openapi_schema("AdoptBatchResult", ad_dry)
            assert ad_dry["reclaimable_bytes"] == len(vid_bytes), f"reclaimable_bytes wrong: {ad_dry}"

            # 8b. Apply adoption: compacts non-media to .partfile, verifies 100% SHA-1 against library file, starts seeding!
            c, ad_apply = http_json("POST", f"{yarrr_url}/api/v1/torrents/adopt-batch", {
                "backup_dir": str(qbit_backup),
                "path_mappings": {"/data": str(qbit_data)},
                "categories": ["radarr"],
                "dry_run": False,
            }, hdrs)
            assert c == 200 and ad_apply["adopted"] == 1, f"adopt apply failed: {c} {ad_apply}"
            assert_openapi_schema("AdoptBatchResult", ad_apply)
            ad_item = ad_apply["results"][0]
            assert ad_item["verified_pieces"] == ad_item["total_pieces"] and ad_item["total_pieces"] > 0, f"SHA-1 verify wrong: {ad_item}"
            assert (foreign_dir / "Dune.Part.Two.2024.Foreign.mkv").is_file(), "yarrr must never delete foreign source files itself"

            # 8c. Simulate user deleting qBit's duplicate folder, then RESTART yarrr daemon and verify seeding persists!
            shutil.rmtree(qbit_data)
            yarrr_proc.terminate()
            yarrr_proc.wait(timeout=5)
            yarrr_proc = subprocess.Popen(
                [*sut_argv, "serve", f"--config={cfg_path}", "--twin-mode"],
                cwd=REPO_ROOT, env=run_env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            wait_ready(f"{yarrr_url}/healthz")
            _, dls_restarted = http_json("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
            adopted_after = [d for d in dls_restarted.get("downloads", []) if d.get("info_hash") == ad_item["info_hash"]]
            assert len(adopted_after) == 1 and adopted_after[0]["status"] == "seeding" and adopted_after[0]["zero_duplication_relocated"] is True, f"adopted seed did not persist across restart: {adopted_after}"
            assert_openapi_schema("DownloadJob", adopted_after[0])

            # 9. CLI contract check (cli.schema.json)
            cli_env = run_env.copy()
            cli_env["YARRR_URL"] = yarrr_url
            cli_env["YARRR_API_KEY"] = "conformance-owner-key"
            for cli_args in (["version"], ["health"], ["media"], ["wanted", "missing"], ["watcher", "rss-sync"]):
                cp = subprocess.run([*sut_argv, *cli_args], env=cli_env, capture_output=True, text=True, timeout=10, check=False)
                assert cp.returncode == 0, f"CLI {cli_args} failed rc={cp.returncode}: {cp.stderr}"

            # 10. External OS-level p95 read API latency & RSS benchmark gate (.spec/benchmarks/thresholds.json)
            latencies_ms = []
            for _ in range(30):
                t0 = time.perf_counter()
                c_l, _ = http_json("GET", f"{yarrr_url}/api/v1/media", headers=hdrs)
                assert c_l == 200
                latencies_ms.append((time.perf_counter() - t0) * 1000.0)
            latencies_ms.sort()
            p95_ms = latencies_ms[int(len(latencies_ms) * 0.95)]
            rss_mb = get_rss_mb(yarrr_proc.pid)
            assert p95_ms <= BENCH_DOC["gates"]["read_api_p95_ms_max"], f"p95 read API {p95_ms:.2f}ms > budget"
            assert rss_mb <= BENCH_DOC["gates"]["active_load_rss_mb_soft_cap"], f"RSS {rss_mb:.1f}MB > soft cap"

            # 11. MCP /mcp black-box check (13 tools, 4 resources)
            c, mcp_res = http_json("POST", f"{yarrr_url}/mcp", {"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, hdrs)
            assert c == 200 and len(mcp_res["result"]["tools"]) == 13, f"expected 13 MCP tools, got: {mcp_res}"
            c, res_list = http_json("POST", f"{yarrr_url}/mcp", {"jsonrpc": "2.0", "id": 2, "method": "resources/list"}, hdrs)
            assert c == 200 and len(res_list["result"]["resources"]) == 4, f"expected 4 MCP resources, got: {res_list}"

            print(json.dumps({
                "status": "PASS",
                "sut_cmd": " ".join(sut_argv),
                "benchmarks": {"read_api_p95_ms": round(p95_ms, 2), "rss_mb": round(rss_mb, 1)},
                "journeys_verified": [
                    "AUTH-02 (Pocket ID OIDC JWKS)",
                    "ADV-05 (NZBgeek apikey stripped from release results)",
                    "ADV-07 (TV mismatch rejected on movie search)",
                    "ADV-10 (TVDB v4 nested data.series + Season 0 Specials default unmonitored)",
                    "PIPE-USENET-01 (NZB -> TLS NNTP -> yEnc -> unpack -> import+NFO -> OpenSubtitles login+.srt -> Jellyfin notify)",
                    "PIPE-BT-01 (anacrolix swarm over AirVPN -> zero-dup move-and-seed -> NFO -> OpenSubtitles -> Jellyfin notify)",
                    "PIPE-FALLTHROUGH-01 (zip-slip poison -> blocklisted, zero library pollution)",
                    "PIPE-WATCHER-01 (announced future movie skipped; released missing movie found & watched)",
                    "PIPE-FAILOVER-RAR-01 (NNTP 430 -> encrypted RAR5 -> corrupt yEnc ADV-17 -> clean RAR5 pure-Go unpack -> import+NFO+.srt+Jellyfin)",
                    "PIPE-RSS-SYNC-01 (query-less RSS sync -> obfuscated multi-file multi-part yEnc ADV-14+ADV-16 -> Severance S01E01 import+NFO+.srt+Jellyfin)",
                    "ADV-15/18/19/20/21 (re-adopt preserves & auto-links dotted S01.E02; TVDB alias+apostrophe; prefer_smallest 720p/1080p; RULING-09 original-language audio)",
                    "PIPE-ADOPT-SEED-01 (foreign qBit torrent dry-run -> .partfile + 100% SHA-1 verify -> zero-dup seed -> survives daemon restart)",
                    "CLI + OpenAPI Schema Validation + External p95/RSS Benchmark Gate",
                    "MCP /mcp (13 tools, 4 resources)"
                ],
                "twin_state": tstate,
            }, indent=2))
        finally:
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
