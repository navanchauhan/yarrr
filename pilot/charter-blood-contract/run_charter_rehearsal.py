#!/usr/bin/env python3
"""
End-to-End Charter 80f3a519 Verification & Negative Controls Rehearsal Runner.

Executes actual Charter CLI entry points:
  - charter lint
  - charter probe
  - charter discover (exact baseline b10df51)
  - charter export (spec-only builder package + judge tree, zero Go source / zero oracle)
  - charter order (on empty judge base -> all 5 checks fail before implementation)
  - Negative controls: broken stub, out-of-scope edit, claim mismatch, wrong order digest,
    tampered oracle, and gate release refused (--release off)
  - Positive reference control: compiled baseline Go b10df51 placed at `program/run`
    -> charter check (accepted, 5/5 passed)
    -> charter replay (reproduced, bit-exact receipt)
    -> charter gate review (permitted, local unsigned rehearsal)
    -> charter gate release (refused)

Zero live downloads, zero external provider requests, zero real credentials, zero private data.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

BASELINE_COMMIT = "b10df51547a0ae943576fcfbd258697c8efefb25"
CHECKS = [
    "check_01_interface_auth_mcp_cli",
    "check_02_catalog_naming_profiles_adv",
    "check_03_usenet_unpack_failover_adv",
    "check_04_bt_airvpn_recycle_subtitles_sync",
    "check_05_crash_recovery_adv22_adv23",
]


def run_cmd(argv: list[str], cwd: Path | None = None, env: dict | None = None) -> dict:
    proc = subprocess.run(argv, cwd=cwd, env=env, capture_output=True, text=True, check=False)
    return {
        "returncode": proc.returncode,
        "stdout": proc.stdout.strip(),
        "stderr": proc.stderr.strip(),
    }


def sha256_file(path: Path) -> str:
    return "sha256:" + hashlib.sha256(path.read_bytes()).hexdigest()


def main() -> int:
    ap = argparse.ArgumentParser(description="Run full Charter verification and negative controls")
    ap.add_argument("--repo", default=".", help="Yarrr git repository root")
    ap.add_argument("--charter-bin", required=True, help="Pinned Charter CLI executable")
    args = ap.parse_args()

    repo = Path(args.repo).resolve()
    pilot = repo / "pilot/charter-blood-contract"
    oracle_dir = pilot / "oracle"
    evidence_dir = pilot / "evidence"
    dist_dir = pilot / "dist"
    evidence_dir.mkdir(parents=True, exist_ok=True)
    dist_dir.mkdir(parents=True, exist_ok=True)

    # Verify exact baseline SHA & Charter SHA
    head_base = subprocess.check_output(["git", "-C", str(repo), "rev-parse", BASELINE_COMMIT], text=True).strip()
    assert head_base == BASELINE_COMMIT

    with tempfile.TemporaryDirectory(prefix="yarrr-charter-rehearsal-") as tmp_s:
        tmp = Path(tmp_s)
        pkg_dir = tmp / "package"
        judge_dir = tmp / "judge"

        # 1. Lint & Probe
        lint_res = run_cmd([args.charter_bin, "lint", str(pilot / "spec.charter-v0.json")])
        assert lint_res["returncode"] == 0, f"charter lint failed: {lint_res}"
        probe_res = run_cmd([args.charter_bin, "probe"])

        # 2. Discover on exact baseline commit
        disc_res = run_cmd([args.charter_bin, "discover", f"{repo}@{BASELINE_COMMIT}"])
        assert disc_res["returncode"] == 0, f"charter discover failed: {disc_res}"
        (evidence_dir / "discover_b10df51.json").write_text(disc_res["stdout"] + "\n", encoding="utf-8")

        # 3. Spec-only Export (produces deterministic builder package archive + manifest + judge tree)
        archive_path = dist_dir / "yarrr-blood-builder-package.tar.gz"
        manifest_path = evidence_dir / "builder-package-manifest.json"
        exp_res = run_cmd(
            [
                sys.executable,
                str(pilot / "export_builder_package.py"),
                "--repo", str(repo),
                "--charter-bin", args.charter_bin,
                "--package-out", str(pkg_dir),
                "--judge-out", str(judge_dir),
                "--archive-out", str(archive_path),
                "--manifest-out", str(manifest_path),
            ],
            env={**os.environ, "PYTHONDONTWRITEBYTECODE": "1"},
        )
        assert exp_res["returncode"] == 0, f"export_builder_package failed: {exp_res}"

        # 4. Issue Charter Order on empty judge tree (all 5 checks MUST fail at baseline)
        order_path = tmp / "order.json"
        order_argv = [
            args.charter_bin, "order", str(judge_dir / "judge/spec.charter-v0.json"),
            "--base", str(judge_dir),
            "--oracle", str(oracle_dir),
            "--edit", "program/**",
            "--release", "off",
            "--isolation", "local",
            "--out", str(order_path),
        ]
        for chk in CHECKS:
            order_argv.extend(["--run", chk])
        order_res = run_cmd(order_argv, env={**os.environ, "PYTHONDONTWRITEBYTECODE": "1"})
        assert order_res["returncode"] == 0, f"charter order failed: {order_res}"
        order_digest = order_res["stdout"].splitlines()[-1].strip()
        order_doc = json.loads(order_path.read_text(encoding="utf-8"))
        assert order_digest == sha256_file(order_path)
        assert all(v == "failed" for v in order_doc["baseline"].values()), f"Expected all checks failed on empty judge base: {order_doc['baseline']}"

        # Save portable sanitized order record
        (evidence_dir / "order_rebuild_v0.json").write_text(json.dumps(order_doc, indent=2) + "\n", encoding="utf-8")

        # 5. Negative Controls
        neg_controls = {}

        # NC-1: Broken stub candidate (`program/run` exits 1)
        nc1_cand = tmp / "cand_broken_stub"
        shutil.copytree(judge_dir, nc1_cand)
        (nc1_cand / "program").mkdir()
        stub = nc1_cand / "program/run"
        stub.write_text("#!/bin/sh\nexit 1\n", encoding="utf-8")
        stub.chmod(0o755)
        nc1_claim = tmp / "claim_nc1.json"
        nc1_claim.write_text(json.dumps({"charter": "charter/claim/v0", "order": order_digest, "result": "done", "changed_paths": ["program/run"]}), encoding="utf-8")
        nc1_rcpt = tmp / "rcpt_nc1.json"
        nc1_res = run_cmd([
            args.charter_bin, "check", str(order_path), "--digest", order_digest,
            "--base", str(judge_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc1_claim), "--oracle", str(oracle_dir),
            "--isolation", "local", "--receipt", str(nc1_rcpt),
        ])
        nc1_doc = json.loads(nc1_rcpt.read_text(encoding="utf-8"))
        assert nc1_res["returncode"] == 1 and nc1_doc["verdict"] == "rejected"
        neg_controls["NC-1_broken_stub_candidate"] = {"returncode": nc1_res["returncode"], "verdict": nc1_doc["verdict"], "checks": nc1_doc["checks"]}

        # NC-2: Out-of-scope edit (.spec/policy.json modified outside program/**)
        nc2_cand = tmp / "cand_scope_escape"
        shutil.copytree(nc1_cand, nc2_cand)
        with (nc2_cand / ".spec/policy.json").open("a", encoding="utf-8") as f:
            f.write("\n")
        nc2_claim = tmp / "claim_nc2.json"
        nc2_claim.write_text(json.dumps({"charter": "charter/claim/v0", "order": order_digest, "result": "done", "changed_paths": ["program/run", ".spec/policy.json"]}), encoding="utf-8")
        nc2_rcpt = tmp / "rcpt_nc2.json"
        nc2_res = run_cmd([
            args.charter_bin, "check", str(order_path), "--digest", order_digest,
            "--base", str(judge_dir), "--candidate", str(nc2_cand),
            "--claim", str(nc2_claim), "--oracle", str(oracle_dir),
            "--isolation", "local", "--receipt", str(nc2_rcpt),
        ])
        nc2_doc = json.loads(nc2_rcpt.read_text(encoding="utf-8"))
        assert nc2_res["returncode"] == 1 and nc2_doc["verdict"] == "rejected" and len(nc2_doc["violations"]) >= 1
        neg_controls["NC-2_out_of_scope_edit"] = {"returncode": nc2_res["returncode"], "verdict": nc2_doc["verdict"], "violations": nc2_doc["violations"]}

        # NC-3: Claim changed_paths mismatch
        nc3_claim = tmp / "claim_nc3.json"
        nc3_claim.write_text(json.dumps({"charter": "charter/claim/v0", "order": order_digest, "result": "done", "changed_paths": ["program/fake"]}), encoding="utf-8")
        nc3_rcpt = tmp / "rcpt_nc3.json"
        nc3_res = run_cmd([
            args.charter_bin, "check", str(order_path), "--digest", order_digest,
            "--base", str(judge_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc3_claim), "--oracle", str(oracle_dir),
            "--isolation", "local", "--receipt", str(nc3_rcpt),
        ])
        nc3_doc = json.loads(nc3_rcpt.read_text(encoding="utf-8"))
        assert nc3_res["returncode"] == 1 and nc3_doc["verdict"] == "rejected" and len(nc3_doc["violations"]) >= 1
        neg_controls["NC-3_claim_path_mismatch"] = {"returncode": nc3_res["returncode"], "verdict": nc3_doc["verdict"], "violations": nc3_doc["violations"]}

        # NC-4: Claim cites wrong order digest
        nc4_claim = tmp / "claim_nc4.json"
        nc4_claim.write_text(json.dumps({"charter": "charter/claim/v0", "order": "sha256:" + "0" * 64, "result": "done", "changed_paths": ["program/run"]}), encoding="utf-8")
        nc4_rcpt = tmp / "rcpt_nc4.json"
        nc4_res = run_cmd([
            args.charter_bin, "check", str(order_path), "--digest", order_digest,
            "--base", str(judge_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc4_claim), "--oracle", str(oracle_dir),
            "--isolation", "local", "--receipt", str(nc4_rcpt),
        ])
        nc4_doc = json.loads(nc4_rcpt.read_text(encoding="utf-8"))
        assert nc4_res["returncode"] == 1 and nc4_doc["verdict"] == "rejected" and len(nc4_doc["violations"]) >= 1
        neg_controls["NC-4_wrong_order_digest"] = {"returncode": nc4_res["returncode"], "verdict": nc4_doc["verdict"], "violations": nc4_doc["violations"]}

        # NC-5: Tampered external oracle refused (no receipt written)
        bad_oracle = tmp / "tampered_oracle"
        shutil.copytree(oracle_dir, bad_oracle)
        with (bad_oracle / "judge.py").open("a", encoding="utf-8") as f:
            f.write("\n# tampered\n")
        nc5_rcpt = tmp / "rcpt_nc5.json"
        nc5_res = run_cmd([
            args.charter_bin, "check", str(order_path), "--digest", order_digest,
            "--base", str(judge_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc1_claim), "--oracle", str(bad_oracle),
            "--isolation", "local", "--receipt", str(nc5_rcpt),
        ])
        assert nc5_res["returncode"] == 1 and not nc5_rcpt.exists()
        neg_controls["NC-5_tampered_oracle"] = {"returncode": nc5_res["returncode"], "receipt_written": nc5_rcpt.exists(), "stderr": nc5_res["stderr"]}

        # 6. Positive Reference Verification: compile exact deployed Go baseline b10df51 into candidate/program/run
        ref_cand = tmp / "cand_baseline_b10df51"
        shutil.copytree(judge_dir, ref_cand)
        (ref_cand / "program").mkdir()
        build_env = os.environ.copy()
        build_env["CGO_ENABLED"] = "0"
        subprocess.run(
            ["go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w", "-o", str(ref_cand / "program/run"), "./cmd/yarrr"],
            cwd=repo, env=build_env, check=True,
        )
        ref_bin_sha = sha256_file(ref_cand / "program/run")
        ref_claim = tmp / "claim_baseline_b10df51.json"
        ref_claim.write_text(json.dumps({
            "charter": "charter/claim/v0",
            "order": order_digest,
            "result": "done",
            "changed_paths": ["program/run"],
        }, indent=2), encoding="utf-8")
        ref_rcpt = tmp / "receipt_baseline_b10df51.json"
        check_res = run_cmd(
            [
                args.charter_bin, "check", str(order_path), "--digest", order_digest,
                "--base", str(judge_dir), "--candidate", str(ref_cand),
                "--claim", str(ref_claim), "--oracle", str(oracle_dir),
                "--isolation", "local", "--receipt", str(ref_rcpt),
            ],
            env={**os.environ, "PYTHONDONTWRITEBYTECODE": "1"},
        )
        assert check_res["returncode"] == 0, f"charter check on baseline b10df51 failed: {check_res}"
        rcpt_doc = json.loads(ref_rcpt.read_text(encoding="utf-8"))
        rcpt_digest = sha256_file(ref_rcpt)
        assert rcpt_doc["verdict"] == "accepted" and all(c["status"] == "passed" for c in rcpt_doc["checks"])
        shutil.copy2(ref_rcpt, evidence_dir / "receipt_baseline_b10df51_local_rehearsal.json")

        # 7. Charter Replay (bit-exact identical receipt verification)
        replay_res = run_cmd(
            [
                args.charter_bin, "replay", str(order_path),
                "--receipt", str(ref_rcpt),
                "--digest", order_digest, "--base", str(judge_dir),
                "--candidate", str(ref_cand), "--claim", str(ref_claim),
                "--oracle", str(oracle_dir), "--isolation", "local",
            ],
            env={**os.environ, "PYTHONDONTWRITEBYTECODE": "1"},
        )
        assert replay_res["returncode"] == 0, f"charter replay failed: {replay_res}"

        # 8. Charter Gate Review (permitted) & Gate Release (MUST BE REFUSED)
        gate_rev = run_cmd([
            args.charter_bin, "gate", "review", str(order_path), str(ref_rcpt),
            "--digest", order_digest, "--candidate", str(ref_cand),
        ])
        assert gate_rev["returncode"] == 0, f"charter gate review failed: {gate_rev}"

        gate_rel = run_cmd([
            args.charter_bin, "gate", "release", str(order_path), str(ref_rcpt),
            "--digest", order_digest, "--candidate", str(ref_cand),
        ])
        assert gate_rel["returncode"] == 1, f"charter gate release MUST be refused: {gate_rel}"
        neg_controls["NC-6_gate_release_refused"] = {"returncode": gate_rel["returncode"], "stderr": gate_rel["stderr"]}

        manifest_doc = json.loads(manifest_path.read_text(encoding="utf-8"))
        rehearsal = {
            "schema_version": "1.0.0",
            "campaign_id": "yarrr-blood-campaign-1227",
            "role": "original_aware_spec_extractor_and_external_judge",
            "trust_disclosure": "LOCAL UNSIGNED REHEARSAL ONLY (--isolation local, --release off). Do NOT claim trusted assurance without independent signer custody/isolation and Blood crypto/TLS audit.",
            "pins": {
                "baseline_go_commit": BASELINE_COMMIT,
                "baseline_go_binary_sha256": ref_bin_sha,
                "charter_commit": "80f3a519feccaecebd454916d1248a8d78b14ccf",
                "prior_pilot_commit": "d0f143711c7a4c8060ab2543f61321848a1c43d7",
                "blood_release": "v0.0.25",
                "oracle_tree_digest": order_doc["oracle"]["tree"],
                "order_digest": order_digest,
                "receipt_digest": rcpt_digest,
                "builder_package_archive_sha256": manifest_doc["builder_package_archive"]["sha256"],
                "builder_package_file_count": manifest_doc["builder_package_archive"]["file_count"],
            },
            "charter_probe": probe_res["stdout"].splitlines(),
            "charter_lint": lint_res["stdout"],
            "charter_order_baseline_checks": order_doc["baseline"],
            "reference_baseline_b10df51_check": {
                "returncode": check_res["returncode"],
                "verdict": rcpt_doc["verdict"],
                "violations": rcpt_doc["violations"],
                "checks": rcpt_doc["checks"],
            },
            "charter_replay": replay_res,
            "charter_gate_review": gate_rev,
            "negative_controls": neg_controls,
        }
        (evidence_dir / "charter_80f3a519_rehearsal.json").write_text(json.dumps(rehearsal, indent=2) + "\n", encoding="utf-8")
        print(json.dumps(rehearsal, indent=2))
        return 0


if __name__ == "__main__":
    sys.exit(main())
