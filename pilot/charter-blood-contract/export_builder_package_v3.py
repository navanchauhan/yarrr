#!/usr/bin/env python3
"""
Deterministic Spec-Only Exporter for Yarrr Blood Rebuild Campaign (v3 Read-Only Adoption Parity Ratchet).

Uses pinned Charter CLI `0ec3262c587f96720a99a2dd09d7f642ed94757f` with native `shared_contracts`
canonical schema disclosure (`format: "sqlite-ddl"` for `.spec/contracts/schema.sql`), running
directly against the UNMODIFIED deployed Go baseline `b10df51547a0ae943576fcfbd258697c8efefb25`
reference (`cmd/yarrr/**`, `internal/**`) with ZERO reference stripping.

Preserves frozen v1 and v2 builder archives untouched and exports v3 to
`dist/yarrr-blood-builder-package-v3.tar.gz` + `evidence/builder-package-v3-manifest.json`.
"""

from __future__ import annotations

import argparse
import gzip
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
CHARTER_V2_COMMIT = "0ec3262c587f96720a99a2dd09d7f642ed94757f"


def sha256_bytes(data: bytes) -> str:
    return "sha256:" + hashlib.sha256(data).hexdigest()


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

    gz_buf = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=gz_buf, mtime=0) as gz:
        gz.write(raw_tar.getvalue())
    gz_bytes = gz_buf.getvalue()
    out_targz.write_bytes(gz_bytes)
    return sha256_bytes(gz_bytes), len(gz_bytes), files_manifest


def main() -> int:
    ap = argparse.ArgumentParser(description="Run Charter 0ec3262c spec-only v3 export with native shared_contracts")
    ap.add_argument("--repo", default=".", help="Yarrr git repo root")
    ap.add_argument("--charter-bin", required=True, help="Path to pinned Charter 0ec3262c CLI executable (or 'python3 -m charter' wrapper)")
    ap.add_argument("--plan", default="pilot/charter-blood-contract/plan-v3.charter-v0.json")
    ap.add_argument("--spec", default="pilot/charter-blood-contract/spec-v3.charter-v0.json")
    ap.add_argument("--package-out", required=True)
    ap.add_argument("--judge-out", required=True)
    ap.add_argument("--archive-out", required=True)
    ap.add_argument("--manifest-out", required=True)
    args = ap.parse_args()

    repo = Path(args.repo).resolve()
    pilot_dir = repo / "pilot/charter-blood-contract"
    overlay_v1 = pilot_dir / "spec-overlay"
    overlay_v2 = pilot_dir / "spec-overlay-v2"
    overlay_v3 = pilot_dir / "spec-overlay-v3"
    plan_path = (repo / args.plan).resolve()
    spec_path = (repo / args.spec).resolve()
    toolchain_path = pilot_dir / "toolchain.blood-v0.0.25.json"

    resolved_base = subprocess.check_output(["git", "-C", str(repo), "rev-parse", BASELINE_COMMIT], text=True).strip()
    assert resolved_base == BASELINE_COMMIT, f"Baseline SHA mismatch: {resolved_base}"

    with tempfile.TemporaryDirectory(prefix="yarrr-export-v3-stage-") as stage_s:
        stage = Path(stage_s)
        # 1. Extract exact baseline .humans and .spec
        git_extract_paths(repo, BASELINE_COMMIT, [".humans", ".spec"], stage)
        # 2. Layer v1 -> v2 -> v3 overlays cleanly
        copy_tree(overlay_v1, stage)
        copy_tree(overlay_v2, stage)
        copy_tree(overlay_v3, stage)
        shutil.copy2(toolchain_path, stage / "toolchain.blood-v0.0.25.json")
        # 3. Stage withheld judge metadata (never enters builder package)
        (stage / "judge").mkdir(parents=True, exist_ok=True)
        shutil.copy2(spec_path, stage / "judge/spec.charter-v0.json")
        (stage / "judge/README.md").write_text(
            "Withheld judge folder for Charter v3 verification. Not included in builder package.\n",
            encoding="utf-8",
        )
        # 4. Stage 100% UNMODIFIED baseline Go source under reference/ for Charter leak detection
        ref_dir = stage / "reference"
        ref_dir.mkdir(parents=True, exist_ok=True)
        git_extract_paths(repo, BASELINE_COMMIT, ["cmd/yarrr", "internal"], ref_dir)

        pkg_out = Path(args.package_out).resolve()
        judge_out = Path(args.judge_out).resolve()
        if pkg_out.exists():
            shutil.rmtree(pkg_out)
        if judge_out.exists():
            shutil.rmtree(judge_out)

        # 5. Invoke pinned Charter 0ec3262c `export` directly on UNMODIFIED reference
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
            print("EXPORT_STDOUT:", proc.stdout)
            print("EXPORT_STDERR:", proc.stderr, file=sys.stderr)
            return proc.returncode

        export_stdout = proc.stdout.strip()
        export_stderr = proc.stderr.strip()

        # 6. Verify ZERO Go source, ZERO hidden oracle/judge, ZERO holdout runner leaked into builder package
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
                or Path(rel).name in (
                    "judge.py", "twins.py", "check_storage_wal.py",
                    "check_v2_contract_clarifications.py", "check_v3_readonly_adoption_parity.py",
                )
            ):
                leaked.append(rel)
        assert not leaked, f"Leaked forbidden files in builder package: {leaked}"

        # 7. Create deterministic tar.gz archive + manifest
        archive_out = Path(args.archive_out).resolve()
        archive_sha, archive_size, files_manifest = write_deterministic_targz(pkg_out, archive_out)

        manifest = {
            "schema_version": "1.0.0",
            "campaign_id": "yarrr-blood-campaign-1227",
            "contract_version": "v3_readonly_adoption_parity",
            "baseline_commit_sha": BASELINE_COMMIT,
            "charter_cli_commit_sha": CHARTER_V2_COMMIT,
            "native_shared_contracts_used": True,
            "reference_source_unmodified_zero_stripping": True,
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
            "archive_name": archive_out.name,
            "archive_sha256": archive_sha,
            "archive_size_bytes": archive_size,
            "file_count": len(files_manifest),
            "charter_export_output": export_stdout.splitlines(),
        }, indent=2))
        return 0


if __name__ == "__main__":
    sys.exit(main())
