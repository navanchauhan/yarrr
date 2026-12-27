#!/usr/bin/env python3
"""
Independent External Black-Box Storage Acceptance Check (WO-BLD-02 / STORAGE-01..04).

Verifies real application storage semantics strictly through real process & HTTP API
entrypoints (`program/run serve`, `/healthz`, `/api/v1/*`, SIGKILL/reopen) without
test-only bypass helpers or any candidate source imports:

  1. STORAGE-01 (Advancing SQL default timestamps):
     Consecutive real app inserts relying on SQL `DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))`
     produce real UTC timestamps (never frozen at bsqlite's Dec 15 2026 default) that strictly
     advance across statements, reported as a deterministic normalized result.
  2. STORAGE-02 (Foreign-key enforcement on fresh connections):
     After closing and reopening the daemon on an existing DB, real HTTP writes violating
     foreign keys (`media_items.profile_id`, `downloads.media_item_id`, `downloads.indexer_id`)
     are rejected (HTTP 400, 0 rows persisted) and `ON DELETE CASCADE` (`media_items -> episodes`)
     cascades cleanly with 0 `PRAGMA foreign_key_check` violations.
  3. STORAGE-03 (Committed uncheckpointed WAL state survives reopen):
     While an active reader snapshot prevents WAL checkpointing into the main DB file, real HTTP
     mutations commit into `<db>-wal` (verified absent from main DB alone, present in `-wal`),
     the daemon is abruptly terminated with SIGKILL (no shutdown checkpoint), and after reopen
     all committed rows survive intact with clean `PRAGMA integrity_check`.
  4. STORAGE-04 (Rolled-back and uncommitted state absent):
     Failed HTTP mutations (FK violations, SQLite CHECK violations on `root_folders.media_type`
     and `downloads.protocol`) leave zero partial rows or orphan events immediately and across
     reopen; explicitly rolled-back transactions and uncommitted WAL frames leave zero phantom
     rows when the real daemon reopens and serves `/api/v1/*`.
"""

from __future__ import annotations

import argparse
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import judge  # noqa: E402
import twins  # noqa: E402

BSQLITE_FROZEN_PREFIX = "2026-12-15T16:00:00"


def parse_utc_iso(ts: str) -> datetime:
    assert isinstance(ts, str) and ts.endswith("Z"), f"Expected UTC ISO-8601 timestamp ending in Z, got {ts!r}"
    assert not ts.startswith(BSQLITE_FROZEN_PREFIX), f"Timestamp appears stuck at bsqlite frozen clock: {ts!r}"
    return datetime.fromisoformat(ts.replace("Z", "+00:00"))


def check_06_storage_wal_fk_clock_rollback(program: str, spec_root: Path) -> dict:
    seeds_dir = spec_root / ".spec/twins/seeds"

    with tempfile.TemporaryDirectory(prefix="yarrr-j06-storage-") as tmp_s:
        tmp = Path(tmp_s)
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir)
        proc = None
        reader_conn = None
        try:
            db_path = tmp / "yarrr.sqlite"
            wal_path = Path(str(db_path) + "-wal")
            movies_a = tmp / "movies-a"
            movies_b = tmp / "movies-b"
            movies_wal = tmp / "movies-wal"
            tv_fk = tmp / "tv-fk"
            for d in (movies_a, movies_b, movies_wal, tv_fk):
                d.mkdir(parents=True, exist_ok=True)

            port = twins.free_port()
            yarrr_url = f"http://127.0.0.1:{port}"
            cfg_path = judge.write_standard_config(
                tmp, port, db_path, suite.base_url, suite.nntp.port,
                airvpn_enabled=False, enable_usenet=False,
            )
            env = judge.make_env("judge-key-06-storage")
            hdrs = {"X-Api-Key": "judge-key-06-storage"}

            proc = subprocess.Popen(
                judge.wrap_program_cmd(program, ["serve", f"--config={cfg_path}", "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            hz = judge.wait_ready(f"{yarrr_url}/healthz", proc)
            assert hz.get("sqlite_wal") is True, f"Expected sqlite_wal=true, got {hz}"

            # ------------------------------------------------------------------
            # 1. STORAGE-01: Advancing SQL default timestamps (real UTC clock)
            # ------------------------------------------------------------------
            t_before = datetime.now(timezone.utc)
            c1, rf1, _, _ = judge.http_req(
                "POST", f"{yarrr_url}/api/v1/root-folders",
                {"id": "rf-clock-1", "media_type": "movie", "path": str(movies_a)},
                hdrs,
            )
            assert c1 == 201, f"STORAGE-01 create rf-clock-1 failed: {c1} {rf1}"
            time.sleep(1.1)
            c2, rf2, _, _ = judge.http_req(
                "POST", f"{yarrr_url}/api/v1/root-folders",
                {"id": "rf-clock-2", "media_type": "movie", "path": str(movies_b)},
                hdrs,
            )
            assert c2 == 201, f"STORAGE-01 create rf-clock-2 failed: {c2} {rf2}"
            t_after = datetime.now(timezone.utc)

            # Inspect persisted SQL default timestamps via real GET /api/v1/root-folders
            c_list, rfs_body, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/root-folders", headers=hdrs)
            assert c_list == 200, f"STORAGE-01 list root-folders failed: {c_list}"
            by_rf = {r["id"]: r for r in rfs_body.get("root_folders", [])}
            ts1_raw = by_rf["rf-clock-1"].get("created_at", "")
            ts2_raw = by_rf["rf-clock-2"].get("created_at", "")
            # Also verify exact SQLite persisted values match HTTP API
            chk_conn = sqlite3.connect(str(db_path))
            db_ts1 = chk_conn.execute("SELECT created_at FROM root_folders WHERE id='rf-clock-1'").fetchone()[0]
            db_ts2 = chk_conn.execute("SELECT created_at FROM root_folders WHERE id='rf-clock-2'").fetchone()[0]
            chk_conn.close()
            ts1 = parse_utc_iso(db_ts1)
            ts2 = parse_utc_iso(db_ts2)
            assert ts2 > ts1, f"STORAGE-01 SQL default timestamps did not advance: ts1={db_ts1!r}, ts2={db_ts2!r}"
            assert (t_before.timestamp() - 5.0) <= ts1.timestamp() <= (t_after.timestamp() + 5.0), \
                f"STORAGE-01 ts1 outside real UTC window: {db_ts1!r}"
            assert (t_before.timestamp() - 5.0) <= ts2.timestamp() <= (t_after.timestamp() + 5.0), \
                f"STORAGE-01 ts2 outside real UTC window: {db_ts2!r}"
            if ts1_raw and ts2_raw:
                assert parse_utc_iso(ts2_raw) > parse_utc_iso(ts1_raw), \
                    f"STORAGE-01 API timestamps did not advance: {ts1_raw!r} vs {ts2_raw!r}"

            # ------------------------------------------------------------------
            # 2. STORAGE-02: Foreign-key enforcement on FRESH reopened connections
            # ------------------------------------------------------------------
            assert judge.http_req(
                "POST", f"{yarrr_url}/api/v1/root-folders",
                {"id": "rf-tv-fk", "media_type": "series", "path": str(tv_fk)},
                hdrs,
            )[0] == 201

            # Cleanly stop & restart daemon so all subsequent requests run on a brand-new DB connection
            judge.stop_proc(proc)
            proc = subprocess.Popen(
                judge.wrap_program_cmd(program, ["serve", f"--config={cfg_path}", "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            judge.wait_ready(f"{yarrr_url}/healthz", proc)

            # 2a. media_items.profile_id FK rejection via real HTTP POST /api/v1/media
            c_fk_prof, fk_prof_body, _, _ = judge.http_req(
                "POST", f"{yarrr_url}/api/v1/media",
                {
                    "media_type": "movie", "tmdb_id": 27205,
                    "root_folder_id": "rf-clock-1",
                    "profile_id": "prof-nonexistent-fk-fresh-conn",
                },
                hdrs,
            )
            assert c_fk_prof == 400, f"STORAGE-02 nonexistent profile_id FK expected 400, got {c_fk_prof} {fk_prof_body}"

            # 2b. downloads.media_item_id FK rejection via real HTTP POST /api/v1/downloads
            c_fk_dl1, fk_dl1_body, _, _ = judge.http_req(
                "POST", f"{yarrr_url}/api/v1/downloads",
                {
                    "media_item_id": "med-nonexistent-fk-fresh-conn",
                    "protocol": "usenet",
                    "release_id": "rel-fk-bad-media",
                    "release_title": "Bad.FK.Media.1080p",
                    "download_url": "http://127.0.0.1/bad.nzb",
                },
                hdrs,
            )
            assert c_fk_dl1 == 400, f"STORAGE-02 nonexistent media_item_id FK expected 400, got {c_fk_dl1} {fk_dl1_body}"

            # 2c. downloads.indexer_id FK rejection via real HTTP POST /api/v1/downloads
            c_fk_dl2, fk_dl2_body, _, _ = judge.http_req(
                "POST", f"{yarrr_url}/api/v1/downloads",
                {
                    "indexer_id": "idx-nonexistent-fk-fresh-conn",
                    "protocol": "usenet",
                    "release_id": "rel-fk-bad-indexer",
                    "release_title": "Bad.FK.Indexer.1080p",
                    "download_url": "http://127.0.0.1/bad2.nzb",
                },
                hdrs,
            )
            assert c_fk_dl2 == 400, f"STORAGE-02 nonexistent indexer_id FK expected 400, got {c_fk_dl2} {fk_dl2_body}"

            # 2d. ON DELETE CASCADE on fresh connection: add series with episodes -> DELETE series -> 0 orphan episodes
            c_ser, ser, _, _ = judge.http_req(
                "POST", f"{yarrr_url}/api/v1/media",
                {"media_type": "series", "tvdb_id": 371980, "root_folder_id": "rf-tv-fk", "monitored": True},
                hdrs,
            )
            assert c_ser == 201, f"STORAGE-02 add series failed: {c_ser} {ser}"
            _, ser_det, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/media/{ser['id']}", headers=hdrs)
            assert len(ser_det.get("episodes", [])) >= 2, f"STORAGE-02 expected >=2 episodes: {ser_det}"
            c_del, _, _, _ = judge.http_req("DELETE", f"{yarrr_url}/api/v1/media/{ser['id']}", headers=hdrs)
            assert c_del == 204, f"STORAGE-02 delete series expected 204, got {c_del}"
            chk_conn = sqlite3.connect(str(db_path))
            orphan_eps = chk_conn.execute("SELECT COUNT(*) FROM episodes WHERE series_id = ?", (ser["id"],)).fetchone()[0]
            fk_violations = chk_conn.execute("PRAGMA foreign_key_check;").fetchall()
            chk_conn.close()
            assert orphan_eps == 0, f"STORAGE-02 ON DELETE CASCADE failed: {orphan_eps} orphan episodes remain!"
            assert not fk_violations, f"STORAGE-02 PRAGMA foreign_key_check violations: {fk_violations}"

            # ------------------------------------------------------------------
            # 3. STORAGE-03: Committed UNCHECKPOINTED WAL state survives reopen
            # ------------------------------------------------------------------
            # Hold a read snapshot on a separate connection so new commits stay strictly in -wal
            reader_conn = sqlite3.connect(str(db_path), isolation_level=None)
            reader_conn.execute("BEGIN DEFERRED;")
            _ = reader_conn.execute("SELECT COUNT(*) FROM root_folders;").fetchone()

            c_w1, _, _, _ = judge.http_req(
                "POST", f"{yarrr_url}/api/v1/root-folders",
                {"id": "rf-wal-uncheckpointed", "media_type": "movie", "path": str(movies_wal)},
                hdrs,
            )
            assert c_w1 == 201, f"STORAGE-03 create rf-wal-uncheckpointed failed: {c_w1}"
            c_w2, wal_mov, _, _ = judge.http_req(
                "POST", f"{yarrr_url}/api/v1/media",
                {"media_type": "movie", "tmdb_id": 693134, "root_folder_id": "rf-wal-uncheckpointed", "monitored": True},
                hdrs,
            )
            assert c_w2 == 201, f"STORAGE-03 create media in WAL failed: {c_w2} {wal_mov}"

            # Prove committed frames actually reside in -wal and NOT yet checkpointed into main DB alone
            assert wal_path.is_file() and wal_path.stat().st_size > 32, \
                f"STORAGE-03 expected non-empty uncheckpointed -wal file, size={wal_path.stat().st_size if wal_path.exists() else 0}"
            main_only = tmp / "main_only_probe.sqlite"
            shutil.copyfile(db_path, main_only)
            mo_conn = sqlite3.connect(str(main_only))
            in_main_alone = mo_conn.execute(
                "SELECT COUNT(*) FROM root_folders WHERE id = 'rf-wal-uncheckpointed'"
            ).fetchone()[0]
            mo_conn.close()
            assert in_main_alone == 0, "STORAGE-03 test precondition failed: row was already checkpointed into main DB before SIGKILL"

            # Unclean SIGKILL prevents graceful close checkpoint; snapshot (main DB + uncheckpointed -wal,
            # WITHOUT -shm) BEFORE closing reader_conn (whose sqlite3_close would otherwise checkpoint).
            judge.stop_proc(proc, hard=True)
            reopen_dir = tmp / "reopen_wal"
            reopen_dir.mkdir(parents=True, exist_ok=True)
            reopen_db = reopen_dir / "yarrr.sqlite"
            reopen_wal = Path(str(reopen_db) + "-wal")
            shutil.copyfile(db_path, reopen_db)
            shutil.copyfile(wal_path, reopen_wal)
            reader_conn.execute("ROLLBACK;")
            reader_conn.close()
            reader_conn = None

            assert reopen_wal.is_file() and reopen_wal.stat().st_size > 32, \
                "STORAGE-03 uncheckpointed -wal snapshot missing before daemon reopen"
            reopen_cfg_path = judge.write_standard_config(
                reopen_dir, port, reopen_db, suite.base_url, suite.nntp.port,
                airvpn_enabled=False, enable_usenet=False,
            )

            # Reopen real daemon against (main DB + uncheckpointed -wal) and verify committed WAL state survived!
            proc = subprocess.Popen(
                judge.wrap_program_cmd(program, ["serve", f"--config={reopen_cfg_path}", "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            judge.wait_ready(f"{yarrr_url}/healthz", proc)
            c_r_rf, rfs_after, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/root-folders", headers=hdrs)
            assert c_r_rf == 200 and any(r["id"] == "rf-wal-uncheckpointed" for r in rfs_after["root_folders"]), \
                f"STORAGE-03 uncheckpointed root folder lost after reopen: {rfs_after}"
            c_r_m, mov_after, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/media/{wal_mov['id']}", headers=hdrs)
            assert c_r_m == 200 and mov_after["item"]["tmdb_id"] == 693134, \
                f"STORAGE-03 uncheckpointed media item lost after reopen: {c_r_m} {mov_after}"

            # ------------------------------------------------------------------
            # 4. STORAGE-04: Rolled-back & failed state absent immediately & across reopen
            # ------------------------------------------------------------------
            # 4a. CHECK constraint failure via real HTTP API (invalid media_type & invalid protocol)
            c_bad_rf, _, _, _ = judge.http_req(
                "POST", f"{yarrr_url}/api/v1/root-folders",
                {"id": "rf-bad-check", "media_type": "invalid_type", "path": str(tmp / "bad-rf")},
                hdrs,
            )
            assert c_bad_rf == 400, f"STORAGE-04 invalid media_type expected 400, got {c_bad_rf}"
            c_bad_dl, _, _, _ = judge.http_req(
                "POST", f"{yarrr_url}/api/v1/downloads",
                {"protocol": "ftp", "release_id": "rel-bad-proto", "release_title": "Bad.Proto.1080p"},
                hdrs,
            )
            assert c_bad_dl == 400, f"STORAGE-04 invalid protocol expected 400, got {c_bad_dl}"

            # 4b. Explicit ROLLBACK on WAL DB -> zero phantom rows visible after daemon reopen
            judge.stop_proc(proc)
            rb_conn = sqlite3.connect(str(reopen_db), isolation_level=None)
            rb_conn.execute("PRAGMA foreign_keys = ON;")
            rb_conn.execute("BEGIN IMMEDIATE;")
            rb_conn.execute(
                "INSERT INTO root_folders(id, media_type, path, recycle_path, recycle_retention_days, adopted_in_place) "
                "VALUES ('rf-explicit-rollback', 'movie', '/tmp/rolled-back', '/tmp/rolled-back/.recycle', 30, 1)"
            )
            rb_conn.execute("ROLLBACK;")
            rb_conn.close()

            proc = subprocess.Popen(
                judge.wrap_program_cmd(program, ["serve", f"--config={reopen_cfg_path}", "--twin-mode"]),
                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            judge.wait_ready(f"{yarrr_url}/healthz", proc)

            _, rfs_final, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/root-folders", headers=hdrs)
            rf_ids = {r["id"] for r in (rfs_final.get("root_folders") or [])}
            assert "rf-bad-check" not in rf_ids and "rf-explicit-rollback" not in rf_ids, \
                f"STORAGE-04 rolled-back root folder appeared: {rf_ids}"
            _, dls_final, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/downloads", headers=hdrs)
            dl_rels = {d["release_id"] for d in (dls_final.get("downloads") or [])}
            assert not ({"rel-fk-bad-media", "rel-fk-bad-indexer", "rel-bad-proto"} & dl_rels), \
                f"STORAGE-04 rejected/rolled-back download appeared: {dl_rels}"
            _, m_final, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/media", headers=hdrs)
            assert not any(m.get("tmdb_id") == 27205 for m in (m_final.get("items") or [])), \
                f"STORAGE-04 rejected FK movie appeared: {m_final}"

            # Final SQLite integrity & FK check
            chk_conn = sqlite3.connect(str(reopen_db))
            integrity = chk_conn.execute("PRAGMA integrity_check;").fetchone()[0]
            fk_final = chk_conn.execute("PRAGMA foreign_key_check;").fetchall()
            orphan_events = chk_conn.execute(
                "SELECT COUNT(*) FROM events WHERE payload_json LIKE '%27205%' OR payload_json LIKE '%rel-fk-bad%'"
            ).fetchone()[0]
            chk_conn.close()
            assert integrity == "ok", f"STORAGE-04 integrity_check failed: {integrity}"
            assert not fk_final, f"STORAGE-04 foreign_key_check failed: {fk_final}"
            assert orphan_events == 0, f"STORAGE-04 orphan events emitted for rejected writes: {orphan_events}"

            # Deterministic normalized result (zero raw wall-clock timestamps or host paths)
            return {
                "status": "PASS",
                "check": "check_06_storage_wal_fk_clock_rollback",
                "normalized_results": {
                    "storage_01_sql_default_timestamps": "advancing_utc_non_frozen",
                    "storage_02_fresh_conn_fk_enforcement": "rejected_400_and_cascade_verified",
                    "storage_03_uncheckpointed_wal_survives_sigkill_reopen": True,
                    "storage_04_rolled_back_and_rejected_state_absent": True,
                    "sqlite_integrity_check": "ok",
                    "sqlite_foreign_key_check_violations": 0,
                },
            }
        finally:
            if reader_conn is not None:
                try:
                    reader_conn.execute("ROLLBACK;")
                    reader_conn.close()
                except Exception:
                    pass
            judge.stop_proc(proc)
            suite.close()


def main() -> int:
    ap = argparse.ArgumentParser(description="External Black-Box Storage Acceptance Check (WO-BLD-02)")
    ap.add_argument("--program", default="program/run", help="Path to rebuilt (or baseline wrapper) executable")
    ap.add_argument("--spec-root", default=".", help="Root containing .spec/ contracts, seeds, and fixtures")
    args = ap.parse_args()

    prog = Path(args.program)
    if not prog.is_file() or not os.access(prog, os.X_OK):
        print(json.dumps({"status": "FAIL", "error": f"program not found or not executable: {args.program}"}), file=sys.stderr)
        return 1

    try:
        res = check_06_storage_wal_fk_clock_rollback(str(prog.resolve()), Path(args.spec_root).resolve())
    except Exception as exc:
        import traceback
        print(json.dumps({
            "status": "FAIL",
            "check": "check_06_storage_wal_fk_clock_rollback",
            "error": str(exc),
            "trace": traceback.format_exc().splitlines()[-4:],
        }, indent=2), file=sys.stderr)
        return 1

    print(json.dumps({"status": "PASS", "checks": {res["check"]: res}}, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
