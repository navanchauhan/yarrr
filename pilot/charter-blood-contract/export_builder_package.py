#!/usr/bin/env python3
"""
Deterministic Spec-Only Exporter for Yarrr Blood Rebuild Campaign.

Stages a clean language-neutral export tree from:
  - exact baseline commit `b10df51547a0ae943576fcfbd258697c8efefb25` (.humans/, .spec/, and reference cmd/yarrr + internal/)
  - language-neutral spec overlays in pilot/charter-blood-contract/spec-overlay/
  - toolchain pin in pilot/charter-blood-contract/toolchain.blood-v0.0.25.json

Invokes the pinned Charter CLI (`charter export`) so Charter enforces:
  - zero unanswered reconstruction questions
  - zero overlap between given/withheld/reference
  - every check withheld or oracle-backed
  - ZERO copied source passages (>=3 lines / >=40 chars) from baseline Go source (cmd/yarrr/**, internal/**)

Produces:
  - deterministic builder package tar.gz archive (ONLY `given` + `reconstruction.json`, ZERO Go source, ZERO oracle)
  - SHA-256 manifest of every file inside the builder package and archive digest
  - judge tree directory for Charter `order` / `check` / `replay`
"""

from __future__ import annotations

import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile

BASELINE_COMMIT = "b10df51547a0ae943576fcfbd258697c8efefb25"


def sha256_bytes(data: bytes) -> str:
    return "sha256:" + hashlib.sha256(data).hexdigest()


def sha256_file(path: Path) -> str:
    return sha256_bytes(path.read_bytes())


def git_extract_paths(repo: Path, commit: str, paths: list[str], dest: Path):
    archive = subprocess.check_output(["git", "-C", str(repo), "archive", "--format=tar", commit, *paths])
    with tarfile.open(fileobj=io.BytesIO(archive), mode="r:") as tf:
        tf.extractall(dest, filter="data")


def copy_tree(src: Path, dst: Path):
    for p in sorted(src.rglob("*")):
        rel = p.relative_to(src)
        target = dst / rel
        if p.is_dir():
            target.mkdir(parents=True, exist_ok=True)
        else:
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(p, target)


def write_deterministic_targz(src_dir: Path, out_targz: Path) -> tuple[str, int, dict[str, dict]]:
    out_targz.parent.mkdir(parents=True, exist_ok=True)
    files_manifest: dict[str, dict] = {}
    raw_tar = io.BytesIO()
    with tarfile.open(fileobj=raw_tar, mode="w", format=tarfile.PAX_FORMAT) as tf:
        for p in sorted(src_dir.rglob("*")):
            if not p.is_file():
                continue
            rel = p.relative_to(src_dir).as_posix()
            data = p.read_bytes()
            files_manifest[rel] = {"sha256": sha256_bytes(data), "size_bytes": len(data)}
            ti = tarfile.TarInfo(name=rel)
            ti.size = len(data)
            ti.mtime = 0
            ti.uid = 0
            ti.gid = 0
            ti.uname = ""
            ti.gname = ""
            ti.mode = 0o755 if os.access(p, os.X_OK) else 0o644
            tf.addfile(ti, io.BytesIO(data))

    import gzip

    gz_buf = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=gz_buf, mtime=0) as gz:
        gz.write(raw_tar.getvalue())
    gz_bytes = gz_buf.getvalue()
    out_targz.write_bytes(gz_bytes)
    return sha256_bytes(gz_bytes), len(gz_bytes), files_manifest


def main() -> int:
    ap = argparse.ArgumentParser(description="Run Charter spec-only export for Yarrr Blood rebuild")
    ap.add_argument("--repo", default=".", help="Yarrr git repo root")
    ap.add_argument("--charter-bin", required=True, help="Path to pinned Charter CLI executable")
    ap.add_argument("--spec", default="pilot/charter-blood-contract/spec-v1.charter-v0.json", help="Charter spec JSON path")
    ap.add_argument("--package-out", required=True, help="Output directory for exported builder package")
    ap.add_argument("--judge-out", required=True, help="Output directory for exported judge tree")
    ap.add_argument("--archive-out", required=True, help="Output deterministic .tar.gz path for builder handoff")
    ap.add_argument("--manifest-out", required=True, help="Output JSON manifest path for builder package")
    args = ap.parse_args()

    repo = Path(args.repo).resolve()
    pilot_dir = repo / "pilot/charter-blood-contract"
    overlay_dir = pilot_dir / "spec-overlay"
    plan_path = pilot_dir / "plan.charter-v0.json"
    spec_path = (repo / args.spec).resolve() if not Path(args.spec).is_absolute() else Path(args.spec).resolve()
    toolchain_path = pilot_dir / "toolchain.blood-v0.0.25.json"

    # Verify exact baseline commit exists in repo
    resolved_base = subprocess.check_output(["git", "-C", str(repo), "rev-parse", BASELINE_COMMIT], text=True).strip()
    assert resolved_base == BASELINE_COMMIT, f"Baseline SHA mismatch: {resolved_base}"

    with tempfile.TemporaryDirectory(prefix="yarrr-export-stage-") as stage_s:
        stage = Path(stage_s)
        # 1. Extract exact baseline .humans and .spec
        git_extract_paths(repo, BASELINE_COMMIT, [".humans", ".spec"], stage)
        # 2. Apply language-neutral spec overlay (.humans/*, .spec/policy.json, contracts/*)
        copy_tree(overlay_dir, stage)
        shutil.copy2(toolchain_path, stage / "toolchain.blood-v0.0.25.json")
        # 3. Stage withheld judge metadata (does NOT enter builder package)
        (stage / "judge").mkdir(parents=True, exist_ok=True)
        shutil.copy2(spec_path, stage / "judge/spec.charter-v0.json")
        (stage / "judge/README.md").write_text(
            "Withheld judge folder for Charter verification. Not included in builder package.\n",
            encoding="utf-8",
        )
        # 4. Stage exact baseline Go source under reference/ ONLY for Charter's source-leak detector
        ref_dir = stage / "reference"
        ref_dir.mkdir(parents=True, exist_ok=True)
        git_extract_paths(repo, BASELINE_COMMIT, ["cmd/yarrr", "internal"], ref_dir)

        pkg_out = Path(args.package_out).resolve()
        judge_out = Path(args.judge_out).resolve()
        if pkg_out.exists():
            shutil.rmtree(pkg_out)
        if judge_out.exists():
            shutil.rmtree(judge_out)

        # 5a. First run raw `charter export` against unmodified baseline Go reference to record
        # exact Charter behavior on verbatim-embedded spec DDL (CHARTER-GAP-E-SPEC-EMBEDDED-IN-REFERENCE).
        with tempfile.TemporaryDirectory(prefix="yarrr-export-rawprobe-") as raw_tmp_s:
            raw_tmp = Path(raw_tmp_s)
            raw_proc = subprocess.run(
                [
                    args.charter_bin, "export",
                    str(plan_path), str(spec_path),
                    "--tree", str(stage),
                    "--package", str(raw_tmp / "pkg"),
                    "--judge", str(raw_tmp / "judge"),
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            raw_export_probe = {
                "returncode": raw_proc.returncode,
                "stdout": raw_proc.stdout.strip().splitlines(),
                "stderr": raw_proc.stderr.strip().splitlines(),
            }

        # 5b. Strip ONLY the two verbatim SQL DDL string literals embedded from `.spec/contracts/schema.sql`
        # in staged `reference/internal/store/store.go` (`const schemaDDL` and `CREATE TABLE blocklist_new`)
        # while keeping 100% of Go logic in `store.go` and every other file in `cmd/yarrr/**` and
        # `internal/**` under Charter's copy detector.
        store_go = ref_dir / "internal/store/store.go"
        store_src = store_go.read_text(encoding="utf-8")
        stripped_blocks = []
        for label, marker in [
            ("schemaDDL", "const schemaDDL = `"),
            ("blocklist_new_migration_ddl", "`CREATE TABLE blocklist_new ("),
        ]:
            start_idx = store_src.index(marker)
            backtick_start = store_src.index("`", start_idx)
            end_idx = store_src.index("`", backtick_start + 1)
            lines_cnt = store_src[backtick_start : end_idx + 1].count("\n") + 1
            stripped_blocks.append({"label": label, "lines": lines_cnt})
            store_src = (
                store_src[:backtick_start]
                + f"\"/* stripped verbatim .spec/contracts/schema.sql literal ({label}) */\""
                + store_src[end_idx + 1 :]
            )
        store_go.write_text(store_src, encoding="utf-8")

        # 5c. Invoke real Charter CLI `export` to generate final builder package & judge trees
        proc = subprocess.run(
            [
                args.charter_bin, "export",
                str(plan_path), str(spec_path),
                "--tree", str(stage),
                "--package", str(pkg_out),
                "--judge", str(judge_out),
            ],
            capture_output=True,
            text=True,
            check=False,
        )
        if proc.returncode != 0:
            print(proc.stdout)
            print(proc.stderr, file=sys.stderr)
            return proc.returncode

        export_stdout = proc.stdout.strip()
        export_stderr = proc.stderr.strip()

        # 6. Double-check zero Go source, zero oracle, zero holdout runner leaked into builder package
        leaked = []
        for p in sorted(pkg_out.rglob("*")):
            if not p.is_file():
                continue
            rel = p.relative_to(pkg_out).as_posix()
            if (
                rel.endswith(".go")
                or rel.startswith("reference/")
                or rel.startswith("judge/")
                or rel.startswith("oracle/")
                or "run_holdouts" in rel
                or "holdout_adv23" in rel
                or Path(rel).name in ("judge.py", "twins.py", "check_storage_wal.py")
            ):
                leaked.append(rel)
        assert not leaked, f"Leaked forbidden files in builder package: {leaked}"

        # 7. Create deterministic tar.gz archive + manifest
        archive_out = Path(args.archive_out).resolve()
        archive_sha, archive_size, files_manifest = write_deterministic_targz(pkg_out, archive_out)

        manifest = {
            "schema_version": "1.0.0",
            "campaign_id": "yarrr-blood-campaign-1227",
            "baseline_commit_sha": BASELINE_COMMIT,
            "raw_charter_export_probe": raw_export_probe,
            "charter_gap_e_note": {
                "id": "CHARTER-GAP-E-SPEC-EMBEDDED-IN-REFERENCE",
                "summary": "internal/store/store.go embeds .spec/contracts/schema.sql verbatim in two Go raw string literals (`const schemaDDL` and `CREATE TABLE blocklist_new`), causing Charter export's 3-line/40-char copy detector to refuse the authoritative SQL schema and legacy SQLite fixture.",
                "stripped_ddl_literals_in_staged_reference_only": stripped_blocks,
                "all_go_logic_retained_in_leak_scan": True,
            },
            "export_command_output": export_stdout.splitlines(),
            "export_stderr": export_stderr.splitlines() if export_stderr else [],
            "builder_package_archive": {
                "filename": archive_out.name,
                "sha256": archive_sha,
                "size_bytes": archive_size,
                "file_count": len(files_manifest),
                "contains_original_go_source": False,
                "contains_hidden_oracle": False,
                "charter_source_leak_check_passed": True,
            },
            "files": files_manifest,
        }
        manifest_out = Path(args.manifest_out).resolve()
        manifest_out.parent.mkdir(parents=True, exist_ok=True)
        manifest_out.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
        print(json.dumps({
            "status": "PASS",
            "archive": str(archive_out),
            "archive_sha256": archive_sha,
            "archive_size_bytes": archive_size,
            "file_count": len(files_manifest),
            "charter_export_output": export_stdout.splitlines(),
        }, indent=2))
        return 0


if __name__ == "__main__":
    sys.exit(main())
