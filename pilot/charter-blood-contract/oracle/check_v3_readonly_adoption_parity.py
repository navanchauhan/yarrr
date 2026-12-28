#!/usr/bin/env python3
"""
External Black-Box Judge Check 08 (v3 Read-Only Adoption Parity Ratchet):
  - ADOPT-V3-01: Unhydrated disk-only TV adoption creates series media_items & media_files,
    links episode_id ONLY to preexisting hydrated episodes (inventing ZERO episodes from
    filenames -> detail.episodes == [] and episode_id unset/empty), excludes decoys/Extras,
    and performs zero renames (files_renamed == 0).
  - ADOPT-V3-02: Pre-hydrated TV series adoption (TVDB Severance tvdb_id=371980) preserves
    and links both SxxExx and dotted Sxx.Eyy files to exact preexisting hydrated episode IDs
    without inventing extra episodes or renaming files.
  - ADOPT-V3-03: Repeat idempotent POST /api/v1/library/adopt reports adopted_items == 0
    (newly created items only) and adopted_files == total_matched_video_files on EVERY call
    (not newly inserted only), deduplicates persisted DB rows, and increments adopted_items
    by +1 / adopted_files to new total when a new folder is added.
  - ADOPT-V3-04: Stat-able content-unreadable (chmod 0000 in 0555 dirs; EACCES on open()
    when non-root) media files adopt via metadata only without reading bytes or mutating
    the tree; unknown root_folder_id fails with HTTP 400 or 404 ErrorEnvelope and zero rows.

Pure-Python external oracle; zero Go/candidate imports; strictly synthetic localhost twins.
"""

from __future__ import annotations

import argparse
import errno
import hashlib
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile
import traceback

sys.path.insert(0, str(Path(__file__).resolve().parent))
import judge  # noqa: E402
import twins  # noqa: E402


def tree_manifest_digest(root: Path) -> str:
    rows = []
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames.sort()
        filenames.sort()
        dp = Path(dirpath)
        st_d = dp.lstat()
        rows.append(["D", dp.relative_to(root).as_posix(), oct(st_d.st_mode & 0o7777)])
        for fn in filenames:
            fp = dp / fn
            st = fp.lstat()
            rows.append(["F", fp.relative_to(root).as_posix(), oct(st.st_mode & 0o7777), st.st_size, st.st_mtime_ns])
    return "sha256:" + hashlib.sha256(json.dumps(rows, separators=(",", ":")).encode("utf-8")).hexdigest()


def restore_writable(root: Path):
    if not root.exists():
        return
    for dirpath, dirnames, filenames in os.walk(root):
        try:
            os.chmod(dirpath, 0o755)
        except Exception:
            pass
        for fn in filenames:
            try:
                os.chmod(Path(dirpath) / fn, 0o644)
            except Exception:
                pass


def check_08_v3_readonly_adoption_parity(program: str, spec_root: Path) -> dict:
    seeds_dir = spec_root / ".spec/twins/seeds"
    details: dict[str, object] = {}

    tmp_s = tempfile.mkdtemp(prefix="yarrr-j08-v3-")
    tmp = Path(tmp_s)
    suite = None
    proc = None
    try:
        suite = twins.FullSyntheticTwinSuite(tmp, seeds_dir)
        movies_root = tmp / "movies_v3"
        tv_unhyd_root = tmp / "tv_unhydrated_v3"
        tv_hyd_root = tmp / "tv_hydrated_v3"
        movies_root.mkdir()
        tv_unhyd_root.mkdir()
        tv_hyd_root.mkdir()

        # ------------------------------------------------------------------
        # Build synthetic trees with chmod 0000 content-unreadable media files
        # ------------------------------------------------------------------
        unreadable_files: list[Path] = []
        readonly_dirs: list[Path] = []

        # 1) Movies tree: 4 synthetic movies + 2 decoys (trailer & Extras sample)
        for i in range(1, 5):
            yr = 2015 + i
            title = f"Quartz Meridian {i:02d}"
            d = movies_root / f"{title} ({yr})"
            d.mkdir(parents=True, exist_ok=True)
            f = d / f"{title} ({yr}).mkv"
            f.write_bytes(f"SYNTH-V3-MOVIE-{i:02d}-".encode("ascii") * 32)
            unreadable_files.append(f)
            readonly_dirs.append(d)

        decoy1 = movies_root / "Quartz Meridian 01 (2016)/Quartz Meridian 01 (2016)-trailer.mp4"
        decoy1.write_bytes(b"TRAILER-DECOY-" * 16)
        unreadable_files.append(decoy1)

        extras_d = movies_root / "Extras"
        extras_d.mkdir(parents=True, exist_ok=True)
        decoy2 = extras_d / "behind-the-scenes-sample.mkv"
        decoy2.write_bytes(b"EXTRAS-DECOY-" * 16)
        unreadable_files.append(decoy2)
        readonly_dirs.append(extras_d)

        # 2) Unhydrated TV tree: 2 invented series (5 episodes incl SxxExx & dotted Sxx.Eyy + 1 sample decoy)
        for rel in (
            "Cobalt Meridian (2020)/Season 01/Cobalt Meridian - S01E01.mkv",
            "Cobalt Meridian (2020)/Season 01/Cobalt Meridian - S01E02.mkv",
            "Cobalt Meridian (2020)/Season 01/Cobalt.Meridian.S01.E03.mkv",
            "Cobalt Meridian (2020)/Season 01/Cobalt.Meridian.S01E01-sample.mkv",
            "Lantern Archive (2022)/Season 02/Lantern Archive - S02E01.mkv",
            "Lantern Archive (2022)/Season 02/Lantern.Archive.S02.E02.mkv",
        ):
            fp = tv_unhyd_root / rel
            fp.parent.mkdir(parents=True, exist_ok=True)
            fp.write_bytes(b"SYNTH-V3-UNHYD-TV-" * 32)
            unreadable_files.append(fp)

        # Apply chmod 0000 on all unreadable media files & 0555 on unhydrated TV dirs
        for fp in unreadable_files:
            os.chmod(fp, 0o000)
        tv_dirs = sorted([p for p in tv_unhyd_root.rglob("*") if p.is_dir()] + [tv_unhyd_root], key=lambda p: len(p.parts), reverse=True)
        for d in tv_dirs:
            os.chmod(d, 0o555)
        for d in readonly_dirs:
            os.chmod(d, 0o555)

        # Verify non-root EACCES enforcement on 0000 files
        non_root = os.geteuid() != 0
        if non_root:
            for fp in unreadable_files:
                assert fp.stat().st_size > 0 and (fp.stat().st_mode & 0o777) == 0
                try:
                    with fp.open("rb") as fh:
                        fh.read(1)
                    raise AssertionError(f"ADOPT-V3-04 expected EACCES on 0000 file {fp.name}")
                except PermissionError as exc:
                    assert exc.errno == errno.EACCES, f"Expected EACCES, got {exc.errno}"

        pre_movies_digest = tree_manifest_digest(movies_root)
        pre_tv_unhyd_digest = tree_manifest_digest(tv_unhyd_root)

        # Start SUT
        api_key = "judge-v3-key-08"
        env = judge.make_env(api_key)
        hdrs = {"X-Api-Key": api_key}
        db_path = tmp / "yarrr_v3.sqlite"
        port = twins.free_port()
        yarrr_url = f"http://127.0.0.1:{port}"
        cfg_path = judge.write_standard_config(tmp, port, db_path, suite.base_url, suite.nntp.port, airvpn_enabled=False, enable_usenet=False)
        proc = subprocess.Popen(
            judge.wrap_program_cmd(program, ["serve", f"--config={cfg_path}", "--twin-mode"]),
            env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
        )
        hz = judge.wait_ready(f"{yarrr_url}/healthz", proc)
        assert hz.get("sqlite_wal") is True

        # Register roots
        for rf_id, mtype, rpath in (
            ("rf-movies-v3", "movie", str(movies_root)),
            ("rf-tv-unhyd-v3", "series", str(tv_unhyd_root)),
            ("rf-tv-hyd-v3", "series", str(tv_hyd_root)),
        ):
            c, _, _, _ = judge.http_req("POST", f"{yarrr_url}/api/v1/root-folders", {"id": rf_id, "media_type": mtype, "path": rpath}, hdrs)
            assert c == 201, f"root-folder {rf_id} creation failed: {c}"

        # ------------------------------------------------------------------
        # ADOPT-V3-01 & ADOPT-V3-04: Unhydrated disk-only TV adoption over 0000 files
        # ------------------------------------------------------------------
        c_tv1, ad_tv1, _, _ = judge.http_req("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-tv-unhyd-v3"}, hdrs)
        assert c_tv1 == 200, f"ADOPT-V3-01 cold TV adopt failed: {c_tv1} {ad_tv1}"
        assert ad_tv1.get("adopted_items") == 2 and ad_tv1.get("adopted_files") == 5 and ad_tv1.get("files_renamed") == 0, \
            f"ADOPT-V3-01 unexpected cold TV summary: {ad_tv1}"

        # Verify ZERO invented episodes on unhydrated disk-only TV series
        c_list, mlist, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/media", headers=hdrs)
        assert c_list == 200
        unhyd_series = [it for it in (mlist.get("items") or []) if it.get("root_folder_id") == "rf-tv-unhyd-v3"]
        assert len(unhyd_series) == 2, f"ADOPT-V3-01 expected 2 series, got {len(unhyd_series)}"
        total_unhyd_files = 0
        for s_item in unhyd_series:
            c_det, det, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/media/{s_item['id']}", headers=hdrs)
            assert c_det == 200
            eps = det.get("episodes") or []
            files = det.get("files") or []
            assert len(eps) == 0, f"ADOPT-V3-01 MUST NOT invent episodes for unhydrated disk-only TV series {s_item['title']!r}; got {len(eps)} episodes"
            for f in files:
                assert not f.get("episode_id"), f"ADOPT-V3-01 unhydrated file MUST NOT link to invented episode_id: {f}"
                p_low = str(f.get("path") or f.get("absolute_path") or "").lower()
                assert "sample" not in p_low and "trailer" not in p_low, f"ADOPT-V3-01 decoy adopted: {f}"
            total_unhyd_files += len(files)
        assert total_unhyd_files == 5, f"ADOPT-V3-01 expected 5 adopted TV files, got {total_unhyd_files}"
        details["ADOPT-V3-01"] = "PASS"

        # ------------------------------------------------------------------
        # ADOPT-V3-02: Pre-hydrated TV series (Severance tvdb_id=371980) preserves
        #              and links both SxxExx and dotted Sxx.Eyy to preexisting episodes
        # ------------------------------------------------------------------
        c_sev, sev, _, _ = judge.http_req(
            "POST", f"{yarrr_url}/api/v1/media",
            {"media_type": "series", "tvdb_id": 371980, "root_folder_id": "rf-tv-hyd-v3", "monitored": True},
            hdrs,
        )
        assert c_sev == 201, f"ADOPT-V3-02 pre-hydrate Severance failed: {c_sev} {sev}"
        c_sdet0, sdet0, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/media/{sev['id']}", headers=hdrs)
        assert c_sdet0 == 200
        pre_eps = sdet0.get("episodes") or []
        assert len(pre_eps) >= 2, f"ADOPT-V3-02 expected >=2 hydrated episodes, got {len(pre_eps)}"
        pre_ep_by_se = {(int(e["season_number"]), int(e["episode_number"])): e["id"] for e in pre_eps}
        assert (1, 1) in pre_ep_by_se and (1, 2) in pre_ep_by_se

        sev_folder = Path(sev["folder_path"])
        sev_s1 = sev_folder / "Season 01"
        sev_s1.mkdir(parents=True, exist_ok=True)
        f_s01e01 = sev_s1 / "Severance - S01E01 - Good News About Hell.mkv"
        f_s01e02 = sev_s1 / "Severance.S01.E02.Half.Loop.1080p.mkv"
        f_sev_sample = sev_s1 / "Severance.S01E01-sample.mkv"
        for fp in (f_s01e01, f_s01e02, f_sev_sample):
            fp.write_bytes(b"SYNTH-V3-HYD-SEV-" * 32)
            os.chmod(fp, 0o000)

        c_hyd1, ad_hyd1, _, _ = judge.http_req("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-tv-hyd-v3"}, hdrs)
        assert c_hyd1 == 200, f"ADOPT-V3-02 adopt hydrated TV failed: {c_hyd1} {ad_hyd1}"
        assert ad_hyd1.get("adopted_items") == 0 and ad_hyd1.get("adopted_files") == 2 and ad_hyd1.get("files_renamed") == 0, \
            f"ADOPT-V3-02 unexpected summary: {ad_hyd1}"

        c_sdet1, sdet1, _, _ = judge.http_req("GET", f"{yarrr_url}/api/v1/media/{sev['id']}", headers=hdrs)
        assert c_sdet1 == 200
        post_eps = sdet1.get("episodes") or []
        post_files = sdet1.get("files") or []
        assert len(post_eps) == len(pre_eps), f"ADOPT-V3-02 episode count changed after adopt: {len(post_eps)} != {len(pre_eps)}"
        assert len(post_files) == 2, f"ADOPT-V3-02 expected 2 linked files, got {len(post_files)}"
        linked_ids = {f.get("episode_id") for f in post_files}
        assert linked_ids == {pre_ep_by_se[(1, 1)], pre_ep_by_se[(1, 2)]}, \
            f"ADOPT-V3-02 SxxExx/dotted Sxx.Eyy linkage mismatch: got {linked_ids}, want {(pre_ep_by_se[(1, 1)], pre_ep_by_se[(1, 2)])}"
        details["ADOPT-V3-02"] = "PASS"

        # ------------------------------------------------------------------
        # ADOPT-V3-03: Repeat idempotent adopt reports TOTAL matched adopted_files
        #              every call (movies + TV) + incremental +1 folder test
        # ------------------------------------------------------------------
        c_m1, ad_m1, _, _ = judge.http_req("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-movies-v3"}, hdrs)
        assert c_m1 == 200 and ad_m1.get("adopted_items") == 4 and ad_m1.get("adopted_files") == 4 and ad_m1.get("files_renamed") == 0, \
            f"ADOPT-V3-03 cold movie adopt failed: {c_m1} {ad_m1}"

        # Repeat adopt on UNCHANGED movies root -> adopted_items == 0, adopted_files == 4 (total matched!)
        c_m2, ad_m2, _, _ = judge.http_req("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-movies-v3"}, hdrs)
        assert c_m2 == 200 and ad_m2.get("adopted_items") == 0 and ad_m2.get("adopted_files") == 4 and ad_m2.get("files_renamed") == 0, \
            f"ADOPT-V3-03 repeat movie adopt MUST report adopted_items=0, adopted_files=4 (total matched), got: {ad_m2}"

        # Repeat adopt on UNCHANGED unhydrated TV root -> adopted_items == 0, adopted_files == 5 (total matched!)
        c_tv2, ad_tv2, _, _ = judge.http_req("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-tv-unhyd-v3"}, hdrs)
        assert c_tv2 == 200 and ad_tv2.get("adopted_items") == 0 and ad_tv2.get("adopted_files") == 5 and ad_tv2.get("files_renamed") == 0, \
            f"ADOPT-V3-03 repeat TV adopt MUST report adopted_items=0, adopted_files=5 (total matched), got: {ad_tv2}"

        # Verify tree manifest unchanged before adding 5th movie
        assert tree_manifest_digest(movies_root) == pre_movies_digest, "ADOPT-V3-04 movies tree mutated!"
        assert tree_manifest_digest(tv_unhyd_root) == pre_tv_unhyd_digest, "ADOPT-V3-04 unhydrated TV tree mutated!"

        # Add 1 new movie folder (mode 0000 file) -> 3rd adopt MUST report adopted_items == 1, adopted_files == 5
        d5 = movies_root / "Quartz Meridian 05 (2020)"
        d5.mkdir()
        f5 = d5 / "Quartz Meridian 05 (2020).mkv"
        f5.write_bytes(b"SYNTH-V3-MOVIE-05-" * 32)
        os.chmod(f5, 0o000)
        os.chmod(d5, 0o555)
        c_m3, ad_m3, _, _ = judge.http_req("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-movies-v3"}, hdrs)
        assert c_m3 == 200 and ad_m3.get("adopted_items") == 1 and ad_m3.get("adopted_files") == 5 and ad_m3.get("files_renamed") == 0, \
            f"ADOPT-V3-03 incremental +1 movie adopt expected items=1, files=5, got: {ad_m3}"

        # Verify zero duplicate rows in SQLite
        conn = sqlite3.connect(str(db_path))
        movie_cnt = conn.execute("SELECT COUNT(*) FROM media_items WHERE root_folder_id = 'rf-movies-v3';").fetchone()[0]
        movie_file_cnt = conn.execute(
            "SELECT COUNT(*) FROM media_files mf JOIN media_items mi ON mf.media_item_id = mi.id WHERE mi.root_folder_id = 'rf-movies-v3';"
        ).fetchone()[0]
        unhyd_ep_cnt = conn.execute(
            "SELECT COUNT(*) FROM episodes e JOIN media_items mi ON e.series_id = mi.id WHERE mi.root_folder_id = 'rf-tv-unhyd-v3';"
        ).fetchone()[0]
        conn.close()
        assert movie_cnt == 5 and movie_file_cnt == 5, f"ADOPT-V3-03 duplicate DB rows: items={movie_cnt} files={movie_file_cnt}"
        assert unhyd_ep_cnt == 0, f"ADOPT-V3-01 SQLite check found {unhyd_ep_cnt} invented episodes for unhydrated TV root"
        details["ADOPT-V3-03"] = "PASS"

        # ------------------------------------------------------------------
        # ADOPT-V3-04 negative boundary: unknown root_folder_id -> 400/404 ErrorEnvelope
        # ------------------------------------------------------------------
        c_bad, bad_body, _, _ = judge.http_req("POST", f"{yarrr_url}/api/v1/library/adopt", {"root_folder_id": "rf-does-not-exist-v3"}, hdrs)
        assert c_bad in (400, 404), f"ADOPT-V3-04 expected 400/404 for unknown root_folder_id, got {c_bad}: {bad_body}"
        assert isinstance(bad_body, dict) and isinstance(bad_body.get("error"), dict) and bad_body["error"].get("code"), \
            f"ADOPT-V3-04 expected ErrorEnvelope, got: {bad_body}"
        details["ADOPT-V3-04"] = f"PASS (non_root_eacces_verified={non_root})"

        return {"status": "PASS", "check": "check_08_v3_readonly_adoption_parity", "details": details}
    finally:
        judge.stop_proc(proc)
        if suite is not None:
            suite.close()
        restore_writable(tmp)
        try:
            import shutil
            shutil.rmtree(tmp, ignore_errors=True)
        except Exception:
            pass


def main() -> int:
    ap = argparse.ArgumentParser(description="External Judge Check 08 (v3 Read-Only Adoption Parity)")
    ap.add_argument("--program", required=True)
    ap.add_argument("--spec-root", default=".")
    args = ap.parse_args()
    try:
        res = check_08_v3_readonly_adoption_parity(args.program, Path(args.spec_root).resolve())
        print(json.dumps(res, indent=2))
        return 0
    except Exception as exc:
        print(json.dumps({
            "status": "FAIL",
            "check": "check_08_v3_readonly_adoption_parity",
            "error": str(exc),
            "trace": traceback.format_exc().splitlines()[-8:],
        }, indent=2), file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
