#!/usr/bin/env python3
"""
External Black-Box Judge Check 07 (v2 Contract Clarification Ratchet):
  - CLI-FLAG-01: Dual `--flag=value` and `--flag value` CLI syntax across `serve`,
    `mcp stdio`, `discover`, `adopt-torrents`, plus contract exit codes.
  - ENVELOPE-01: Machine-readable v2 OpenAPI response envelopes across all major
    endpoints (`GET /api/v1/media/{id}`, `POST /api/v1/library/adopt`,
    `GET /api/v1/airvpn/status`, `POST /api/v1/airvpn/select-best-server`, and list endpoints).
  - HYDRATE-01..03: Movie & series ID-only POST /api/v1/media metadata hydration
    without `title`, idempotent repeat, Season 0 monitored=false, and 400 ErrorEnvelope
    boundary failures leaving zero persisted rows.
  - LEASE-01: Live active worker lease (`worker_lease_id` matching `/healthz`
    `recovery.worker_id`), UTC `heartbeat_at`, `/healthz` `recovery.active_leases >= 1`
    during active execution, and clean release back to `active_leases == 0`.

Pure-Python external oracle; zero Go/candidate imports; strictly synthetic localhost twins.
"""

from __future__ import annotations

import argparse
from datetime import datetime
import hashlib
import http.server
import json
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import traceback

sys.path.insert(0, str(Path(__file__).resolve().parent))
import judge  # noqa: E402
import twins  # noqa: E402


def validate_v2_schema(openapi_doc: dict, schema_name: str, payload):
    sch = openapi_doc["components"]["schemas"][schema_name]
    assert isinstance(payload, dict), f"{schema_name}: expected JSON object, got {type(payload).__name__}"
    for req in sch.get("required", []):
        assert req in payload, f"{schema_name}: missing required key {req!r} in {sorted(payload.keys())}"
    for prop, prop_sch in sch.get("properties", {}).items():
        if prop not in payload:
            continue
        val = payload[prop]
        if "$ref" in prop_sch:
            if val is None:
                continue
            ref_name = prop_sch["$ref"].split("/")[-1]
            validate_v2_schema(openapi_doc, ref_name, val)
            continue
        t = prop_sch.get("type")
        allowed = t if isinstance(t, list) else ([t] if t else [])
        if val is None:
            if "null" in allowed or prop not in sch.get("required", []):
                continue
            raise AssertionError(f"{schema_name}.{prop}: unexpected null for required field")
        if "string" in allowed:
            assert isinstance(val, str), f"{schema_name}.{prop}: expected str, got {type(val).__name__}"
        elif "boolean" in allowed:
            assert isinstance(val, bool), f"{schema_name}.{prop}: expected bool, got {type(val).__name__}"
        elif "integer" in allowed:
            assert isinstance(val, int) and not isinstance(val, bool), f"{schema_name}.{prop}: expected int, got {type(val).__name__}"
        elif "number" in allowed:
            assert isinstance(val, (int, float)) and not isinstance(val, bool), f"{schema_name}.{prop}: expected number"
        elif "array" in allowed:
            assert isinstance(val, list), f"{schema_name}.{prop}: expected array, got {type(val).__name__}"
        elif "object" in allowed:
            assert isinstance(val, dict), f"{schema_name}.{prop}: expected object, got {type(val).__name__}"
        if "enum" in prop_sch and isinstance(val, str):
            assert val in prop_sch["enum"], f"{schema_name}.{prop}: value {val!r} not in {prop_sch['enum']}"


def parse_utc(ts: str) -> datetime:
    assert isinstance(ts, str) and ts.strip(), f"empty timestamp: {ts!r}"
    s = ts.strip()
    if s.endswith("Z"):
        s = s[:-1] + "+00:00"
    dt = datetime.fromisoformat(s)
    assert dt.tzinfo is not None, f"timestamp missing UTC timezone: {ts!r}"
    return dt


def run_mcp_stdio_initialize(program: str, argv: list[str], env: dict[str, str]):
    init_req = json.dumps({
        "jsonrpc": "2.0",
        "id": 1,
        "method": "initialize",
        "params": {"protocolVersion": "2024-11-05", "capabilities": {}, "clientInfo": {"name": "v2-judge", "version": "1.0"}},
    }) + "\n"
    proc = subprocess.run(
        judge.wrap_program_cmd(program, argv),
        input=init_req,
        env=env,
        capture_output=True,
        text=True,
        timeout=20,
        check=False,
    )
    assert proc.returncode == 0, f"mcp stdio {argv} failed rc={proc.returncode} stderr={proc.stderr[:400]}"
    lines = [ln.strip() for ln in proc.stdout.splitlines() if ln.strip()]
    assert lines, f"mcp stdio {argv} produced empty stdout"
    resp = json.loads(lines[0])
    assert resp.get("jsonrpc") == "2.0" and resp.get("id") == 1 and "result" in resp, f"unexpected mcp init resp: {resp}"


def check_07_v2_cli_envelopes_hydration_lease(program: str, spec_root: Path) -> dict:
    openapi_doc = json.loads((spec_root / ".spec/contracts/openapi.json").read_text(encoding="utf-8"))
    seeds_dir = spec_root / ".spec/twins/seeds"
    details: dict[str, object] = {}

    with tempfile.TemporaryDirectory(prefix="yarrr-j07-v2-") as tmp_s:
        tmp = Path(tmp_s)
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir)
        proc_eq = None
        proc_sp = None
        tor_srv = None
        try:
            movies_root = tmp / "movies"
            tv_root = tmp / "tv"
            movies_root.mkdir()
            tv_root.mkdir()
            api_key = "judge-v2-key-07"
            env = judge.make_env(api_key)
            hdrs = {"X-Api-Key": api_key}

            # ------------------------------------------------------------------
            # 1. CLI-FLAG-01: version, invalid usage exit=2, dual `--config=<p>`
            #    and `--config <p>` for BOTH `serve` and `mcp stdio`
            # ------------------------------------------------------------------
            p_ver = subprocess.run(judge.wrap_program_cmd(program, ["version"]), env=env, capture_output=True, text=True, timeout=15)
            assert p_ver.returncode == 0 and p_ver.stdout.strip(), f"version failed: {p_ver.returncode} {p_ver.stdout}"

            for bad_argv in (["unknown-v2-subcmd"], ["mcp", "invalid"], ["discover", "--not-a-real-flag"]):
                p_bad = subprocess.run(judge.wrap_program_cmd(program, bad_argv), env=env, capture_output=True, text=True, timeout=15)
                assert p_bad.returncode == 2, f"CLI-FLAG-01 expected rc=2 for {bad_argv}, got {p_bad.returncode}"

            # 1a. Start daemon with `--config=<path>` (equals form)
            db_eq = tmp / "yarrr_eq.sqlite"
            port_eq = twins.free_port()
            cfg_eq = judge.write_standard_config(tmp, port_eq, db_eq, suite.base_url, suite.nntp.port)
            proc_eq = subprocess.Popen(
                judge.wrap_program_cmd(program, ["serve", f"--config={cfg_eq}", "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            hz_eq = judge.wait_ready(f"http://127.0.0.1:{port_eq}/healthz", proc_eq)
            validate_v2_schema(openapi_doc, "HealthStatus", hz_eq)
            judge.stop_proc(proc_eq)
            proc_eq = None

            # 1b. MCP stdio with BOTH `--config=<path>` and `--config <path>`
            run_mcp_stdio_initialize(program, ["mcp", "stdio", f"--config={cfg_eq}", "--twin-mode"], env)
            run_mcp_stdio_initialize(program, ["mcp", "stdio", "--config", str(cfg_eq), "--twin-mode"], env)

            # 1c. Start main test daemon with `--config <path>` (space-separated form!)
            db_path = tmp / "yarrr_v2.sqlite"
            port = twins.free_port()
            yarrr_url = f"http://127.0.0.1:{port}"
            cfg_path = judge.write_standard_config(tmp, port, db_path, suite.base_url, suite.nntp.port)
            proc_sp = subprocess.Popen(
                judge.wrap_program_cmd(program, ["serve", "--config", str(cfg_path), "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            hz = judge.wait_ready(f"{yarrr_url}/healthz", proc_sp)
            validate_v2_schema(openapi_doc, "HealthStatus", hz)

            # 1d. Thin CLI `discover` with BOTH `--q=dune --type=movie` AND `--q dune --type movie`
            cli_env = {**env, "YARRR_URL": yarrr_url, "YARRR_API_KEY": api_key}
            for disc_argv in (
                ["discover", "--q=dune", "--type=movie"],
                ["discover", "--q", "dune", "--type", "movie"],
            ):
                p_d = subprocess.run(judge.wrap_program_cmd(program, disc_argv), env=cli_env, capture_output=True, text=True, timeout=15)
                assert p_d.returncode == 0, f"CLI-FLAG-01 {disc_argv} failed rc={p_d.returncode}: {p_d.stdout} {p_d.stderr}"
                disc_json = json.loads(p_d.stdout)
                validate_v2_schema(openapi_doc, "DiscoverSearchResponse", disc_json)
                assert disc_json.get("results"), f"CLI-FLAG-01 empty discover results: {disc_json}"

            details["CLI-FLAG-01"] = "PASS"

            # ------------------------------------------------------------------
            # 2. ENVELOPE-01 & HYDRATE-01..03: Machine-readable response envelopes,
            #    ID-only movie & series hydration without title, error boundaries
            # ------------------------------------------------------------------
            c_meta, meta_body, _, _ = judge.http_req("GET", f"{yarrr_url}/.well-known/oauth-protected-resource")
            assert c_meta == 200
            validate_v2_schema(openapi_doc, "OAuthProtectedResourceMetadata", meta_body)

            c_rf1, rf1, _, _ = judge.http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-movies-v2", "media_type": "movie", "path": str(movies_root)}, hdrs)
            assert c_rf1 == 201
            validate_v2_schema(openapi_doc, "RootFolder", rf1)

            c_rf2, rf2, _, _ = judge.http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": "rf-tv-v2", "media_type": "series", "path": str(tv_root)}, hdrs)
            assert c_rf2 == 201
            validate_v2_schema(openapi_doc, "RootFolder", rf2)

            c_rfl, rfl, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/root-folders", headers=hdrs)
            assert c_rfl == 200
            validate_v2_schema(openapi_doc, "RootFolderListResponse", rfl)

            # Adopt empty root -> AdoptionSummary with exact adopted_files & files_renamed==0
            c_ad, ad_body, _, _ = judge.http_req("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-movies-v2"}, hdrs)
            assert c_ad == 200, f"ENVELOPE-01 adopt failed: {c_ad} {ad_body}"
            validate_v2_schema(openapi_doc, "AdoptionSummary", ad_body)
            assert ad_body["root_folder_id"] == "rf-movies-v2" and ad_body["adopted_files"] == 0 and ad_body["files_renamed"] == 0

            # AirVPN status & select-best envelopes (including boolean auto_heal_enabled)
            c_av, av_body, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/airvpn/status", headers=hdrs)
            assert c_av == 200
            validate_v2_schema(openapi_doc, "AirVPNStatus", av_body)
            assert isinstance(av_body["auto_heal_enabled"], bool)

            c_best, best_body, _, _ = judge.http_req("POST", f"{yarrr_url}/api/v1/airvpn/select-best-server", {}, hdrs)
            assert c_best == 200
            validate_v2_schema(openapi_doc, "AirVPNSelectBestResponse", best_body)

            # Profiles, Indexers, Downloads, Recycle list envelopes
            for path_ep, schema_name in (
                ("/api/v1/profiles", "ProfileListResponse"),
                ("/api/v1/indexers", "IndexerListResponse"),
                ("/api/v1/downloads", "DownloadListResponse"),
                ("/api/v1/recycle", "RecycleListResponse"),
            ):
                c_ep, ep_body, _, _ = judge.http_req("GET", f"{yarrr_url}{path_ep}", headers=hdrs)
                assert c_ep == 200, f"{path_ep} failed: {c_ep}"
                validate_v2_schema(openapi_doc, schema_name, ep_body)

            # HYDRATE-01: Movie ID-only POST /api/v1/media (NO title) -> hydrated from TMDB
            c_m1, m1, _, _ = judge.http_req(
                "POST", f"{yarrr_url}/api/v1/media",
                {"media_type": "movie", "tmdb_id": 693134, "root_folder_id": "rf-movies-v2", "monitored": True},
                hdrs,
            )
            assert c_m1 == 201, f"HYDRATE-01 movie ID-only failed: {c_m1} {m1}"
            validate_v2_schema(openapi_doc, "MediaItem", m1)
            assert m1["title"] == "Dune: Part Two" and m1.get("year") == 2024
            assert "[tmdbid-693134]" in m1["folder_path"] and m1["folder_path"].startswith(str(movies_root))
            assert m1.get("availability_status") in ("announced", "in_cinemas", "released")
            assert m1.get("library_status") in ("unreleased", "missing", "downloading", "available")

            # Repeat same tmdb_id -> idempotent, no duplicate row
            c_m1_dup, m1_dup, _, _ = judge.http_req(
                "POST", f"{yarrr_url}/api/v1/media",
                {"media_type": "movie", "tmdb_id": 693134, "root_folder_id": "rf-movies-v2", "monitored": True},
                hdrs,
            )
            assert c_m1_dup == 201 and m1_dup["id"] == m1["id"], f"HYDRATE-01 repeat created duplicate: {m1_dup}"

            # Media detail envelope for movie (`item`, `files`, `episodes`)
            c_md, md, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/media/{m1['id']}", headers=hdrs)
            assert c_md == 200
            validate_v2_schema(openapi_doc, "MediaItemDetail", md)
            assert md["item"]["id"] == m1["id"] and md["item"]["title"] == "Dune: Part Two"
            details["HYDRATE-01"] = "PASS"

            # HYDRATE-02: Series ID-only POST /api/v1/media (NO title) -> hydrated from TVDB with episodes
            c_s1, s1, _, _ = judge.http_req(
                "POST", f"{yarrr_url}/api/v1/media",
                {"media_type": "series", "tvdb_id": 371980, "root_folder_id": "rf-tv-v2", "monitored": True},
                hdrs,
            )
            assert c_s1 == 201, f"HYDRATE-02 series ID-only failed: {c_s1} {s1}"
            validate_v2_schema(openapi_doc, "MediaItem", s1)
            assert s1["title"] == "Severance" and "[tvdbid-371980]" in s1["folder_path"]

            c_sd, sd, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/media/{s1['id']}", headers=hdrs)
            assert c_sd == 200
            validate_v2_schema(openapi_doc, "MediaItemDetail", sd)
            eps = sd.get("episodes") or []
            assert len(eps) >= 2, f"HYDRATE-02 expected >=2 hydrated episodes, got {eps}"
            for ep in eps:
                validate_v2_schema(openapi_doc, "Episode", ep)
            s0_eps = [e for e in eps if e["season_number"] == 0]
            reg_eps = [e for e in eps if e["season_number"] > 0]
            assert reg_eps and all(e["monitored"] is True for e in reg_eps), f"HYDRATE-02 regular seasons should be monitored: {reg_eps}"
            if s0_eps:
                assert all(e["monitored"] is False for e in s0_eps), f"HYDRATE-02 season 0 specials must default unmonitored: {s0_eps}"

            c_ml, ml, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/media", headers=hdrs)
            assert c_ml == 200
            validate_v2_schema(openapi_doc, "MediaListResponse", ml)
            assert len(ml["items"]) == 2
            details["ENVELOPE-01"] = "PASS"
            details["HYDRATE-02"] = "PASS"

            # HYDRATE-03: Boundary/failure responses -> 400 ErrorEnvelope, 0 new rows persisted
            for label, payload in (
                ("bad_root_new_tmdb", {"media_type": "movie", "tmdb_id": 27205, "root_folder_id": "rf-does-not-exist", "monitored": True}),
                ("unknown_tmdb_404", {"media_type": "movie", "tmdb_id": 99999999, "root_folder_id": "rf-movies-v2", "monitored": True}),
                ("unknown_tvdb_404", {"media_type": "series", "tvdb_id": 99999999, "root_folder_id": "rf-tv-v2", "monitored": True}),
                ("unsupported_media_type", {"media_type": "book", "root_folder_id": "rf-movies-v2"}),
            ):
                c_err, err_body, _, _ = judge.http_req("POST", f"{yarrr_url}/api/v1/media", payload, hdrs)
                assert c_err == 400, f"HYDRATE-03 {label} expected 400, got {c_err} {err_body}"
                validate_v2_schema(openapi_doc, "ErrorEnvelope", err_body)
            _, ml_after, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/media", headers=hdrs)
            assert len(ml_after["items"]) == 2, f"HYDRATE-03 boundary errors leaked rows: {len(ml_after['items'])}"
            details["HYDRATE-03"] = "PASS"

            # ------------------------------------------------------------------
            # 3. LEASE-01: Live active worker lease, UTC heartbeat_at, and
            #    /healthz recovery.active_leases >= 1 while active -> 0 on exit
            # ------------------------------------------------------------------
            no_peer_bytes = twins.bencode({
                "announce": f"http://127.0.0.1:{twins.free_port()}/announce",
                "info": {
                    "name": "V2.Lease.Probe.2024.1080p.mkv",
                    "length": 16384,
                    "piece length": 16384,
                    "pieces": hashlib.sha1(b"V2-LEASE-HEARTBEAT-PROBE-0123456" * 512).digest(),
                },
            })

            class TorHandler(http.server.BaseHTTPRequestHandler):
                def do_GET(self):
                    self.send_response(200)
                    self.send_header("Content-Type", "application/x-bittorrent")
                    self.end_headers()
                    self.wfile.write(no_peer_bytes)

                def log_message(self, fmt, *a):
                    pass

            tor_port = twins.free_port()
            tor_srv = http.server.HTTPServer(("127.0.0.1", tor_port), TorHandler)
            threading.Thread(target=tor_srv.serve_forever, daemon=True).start()

            c_dl, dl_body, _, _ = judge.http_req(
                "POST", f"{yarrr_url}/api/v1/downloads",
                {
                    "media_item_id": m1["id"],
                    "protocol": "bittorrent",
                    "release_id": "v2-lease-probe-bt",
                    "release_title": "Dune.Part.Two.2024.1080p.LeaseProbe",
                    "download_url": f"http://127.0.0.1:{tor_port}/lease.torrent",
                },
                hdrs,
            )
            assert c_dl == 202, f"LEASE-01 enqueue failed: {c_dl} {dl_body}"
            validate_v2_schema(openapi_doc, "DownloadJob", dl_body)

            deadline = time.monotonic() + 20.0
            active_observed = False
            observed_worker_id = ""
            while time.monotonic() < deadline:
                _, hz_live, _, _ = judge.http_req("GET", f"{yarrr_url}/healthz")
                _, dls_live, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
                validate_v2_schema(openapi_doc, "DownloadListResponse", dls_live)
                api_row = next((d for d in (dls_live.get("downloads") or []) if d["id"] == dl_body["id"]), None)
                conn = sqlite3.connect(str(db_path))
                sql_row = conn.execute(
                    "SELECT status, worker_lease_id, heartbeat_at FROM downloads WHERE id = ?",
                    (dl_body["id"],),
                ).fetchone()
                conn.close()
                rec = hz_live.get("recovery") or {}
                if (
                    sql_row
                    and sql_row[0] in ("fetching_metadata", "downloading")
                    and sql_row[1]
                    and sql_row[2]
                    and api_row
                    and api_row.get("worker_lease_id") == sql_row[1]
                    and rec.get("worker_id") == sql_row[1]
                    and rec.get("active_leases", 0) >= 1
                ):
                    parse_utc(sql_row[2])
                    observed_worker_id = sql_row[1]
                    active_observed = True
                    break
                time.sleep(0.2)
            assert active_observed, "LEASE-01 active BT download did not persist worker_lease_id + UTC heartbeat_at + /healthz active_leases >= 1"

            # Restart against the same DB with AirVPN fail-closed (no --twin-mode, no wg config)
            # so the in-flight BT job transitions cleanly to paused_vpn_down and releases its lease deterministically.
            judge.stop_proc(proc_sp)
            cfg_down = judge.write_standard_config(
                tmp, port, db_path, suite.base_url, suite.nntp.port,
                airvpn_enabled=True, wg_path="", enable_usenet=False,
            )
            proc_sp = subprocess.Popen(
                judge.wrap_program_cmd(program, ["serve", "--config", str(cfg_down)]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            judge.wait_ready(f"{yarrr_url}/healthz", proc_sp)
            rel_deadline = time.monotonic() + 15.0
            released_ok = False
            last_state = None
            while time.monotonic() < rel_deadline:
                _, hz_after, _, _ = judge.http_req("GET", f"{yarrr_url}/healthz")
                conn = sqlite3.connect(str(db_path))
                row_after = conn.execute(
                    "SELECT status, worker_lease_id FROM downloads WHERE id = ?",
                    (dl_body["id"],),
                ).fetchone()
                conn.close()
                last_state = {"row": row_after, "recovery": hz_after.get("recovery")}
                if (
                    row_after
                    and row_after[0] == "paused_vpn_down"
                    and not (row_after[1] or "")
                    and (hz_after.get("recovery") or {}).get("active_leases", -1) == 0
                ):
                    released_ok = True
                    break
                time.sleep(0.2)
            assert released_ok, f"LEASE-01 lease did not release cleanly on paused_vpn_down: {last_state}"
            details["LEASE-01"] = {"status": "PASS", "observed_worker_id": observed_worker_id, "released_status": "paused_vpn_down"}

        finally:
            if tor_srv is not None:
                tor_srv.shutdown()
            judge.stop_proc(proc_eq)
            judge.stop_proc(proc_sp)
            suite.close()

    return {"status": "PASS", "check": "check_07_v2_cli_envelopes_hydration_lease", "details": details}


def main() -> int:
    ap = argparse.ArgumentParser(description="External judge check 07: v2 CLI, envelopes, hydration, and active worker lease")
    ap.add_argument("--program", required=True)
    ap.add_argument("--spec-root", default=".")
    args = ap.parse_args()
    try:
        res = check_07_v2_cli_envelopes_hydration_lease(args.program, Path(args.spec_root).resolve())
        print(json.dumps(res, indent=2))
        return 0
    except Exception as exc:
        err = {
            "status": "FAIL",
            "check": "check_07_v2_cli_envelopes_hydration_lease",
            "error": str(exc),
            "trace": traceback.format_exc().splitlines()[-6:],
        }
        print(json.dumps(err, indent=2), file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
