#!/usr/bin/env python3
"""
Charter v0 -> v1 Ratchet & Full Verification Rehearsal Runner (WO-BLD-02 Storage Closure).

Preserves the frozen v0 artifacts (`order_rebuild_v0.json`, `receipt_baseline_b10df51_local_rehearsal.json`,
`charter_80f3a519_rehearsal.json`) intact while executing Charter's real `ratchet` and `order --after`
pipeline from v0 (`85cb5d179949de5fc141c0716d072ecbf589ae83`) to v1 (adding `check_06_storage_wal_fk_clock_rollback`
and public conformance vectors `STORAGE-01..04`).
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
V0_CONTRACT_COMMIT = "85cb5d179949de5fc141c0716d072ecbf589ae83"
EXPECTED_V0_JUDGE_TREE = "sha256:794ebb94872916bca5aa548a98bc9ef50568145e3ba4453cdfd547aa22f2c304"
EXPECTED_V0_ORACLE_TREE = "sha256:5548520c585b9b7f70d364e3810e2cb2e709153398777690d3a0d100cd277781"

CHECKS_V1 = [
    "check_01_interface_auth_mcp_cli",
    "check_02_catalog_naming_profiles_adv",
    "check_03_usenet_unpack_failover_adv",
    "check_04_bt_airvpn_recycle_subtitles_sync",
    "check_05_crash_recovery_adv22_adv23",
    "check_06_storage_wal_fk_clock_rollback",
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


def git_extract(repo: Path, commit: str, paths: list[str], dest: Path):
    archive = subprocess.check_output(["git", "-C", str(repo), "archive", "--format=tar", commit, *paths])
    with tarfile.open(fileobj=io.BytesIO(archive), mode="r:") as tf:
        tf.extractall(dest, filter="data")


def main() -> int:
    ap = argparse.ArgumentParser(description="Run Charter v0->v1 ratchet, order --after, check, replay, and negative controls")
    ap.add_argument("--repo", default=".", help="Yarrr git repo root")
    ap.add_argument("--charter-bin", required=True, help="Pinned Charter CLI executable")
    args = ap.parse_args()

    repo = Path(args.repo).resolve()
    pilot = repo / "pilot/charter-blood-contract"
    oracle_v1_dir = pilot / "oracle"
    evidence_dir = pilot / "evidence"
    dist_dir = pilot / "dist"

    assert subprocess.check_output(["git", "-C", str(repo), "rev-parse", BASELINE_COMMIT], text=True).strip() == BASELINE_COMMIT
    assert subprocess.check_output(["git", "-C", str(repo), "rev-parse", V0_CONTRACT_COMMIT], text=True).strip() == V0_CONTRACT_COMMIT

    with tempfile.TemporaryDirectory(prefix="yarrr-charter-v1-ratchet-") as tmp_s:
        tmp = Path(tmp_s)
        clean_env = {**os.environ, "PYTHONDONTWRITEBYTECODE": "1"}

        # 1. Lint v1 spec
        lint_res = run_cmd([args.charter_bin, "lint", str(pilot / "spec-v1.charter-v0.json")])
        assert lint_res["returncode"] == 0, f"charter lint v1 failed: {lint_res}"

        # 2. Reconstruct exact v0 judge tree and v0 oracle tree from committed v0 snapshot 85cb5d1
        v0_checkout = tmp / "v0_checkout"
        v0_checkout.mkdir()
        git_extract(repo, V0_CONTRACT_COMMIT, ["pilot/charter-blood-contract"], v0_checkout)
        oracle_v0_dir = v0_checkout / "pilot/charter-blood-contract/oracle"

        # Stage exact v0 export source using v0_checkout overlay + b10df51 baseline
        pkg_v0_dir = tmp / "package_v0"
        judge_v0_dir = tmp / "judge_v0"
        v0_stage = tmp / "stage_v0"
        v0_stage.mkdir()
        git_extract(repo, BASELINE_COMMIT, [".humans", ".spec"], v0_stage)
        v0_overlay = v0_checkout / "pilot/charter-blood-contract/spec-overlay"
        for p in sorted(v0_overlay.rglob("*")):
            rel = p.relative_to(v0_overlay)
            dst = v0_stage / rel
            if p.is_dir():
                dst.mkdir(parents=True, exist_ok=True)
            else:
                dst.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(p, dst)
        shutil.copy2(v0_checkout / "pilot/charter-blood-contract/toolchain.blood-v0.0.25.json", v0_stage / "toolchain.blood-v0.0.25.json")
        (v0_stage / "judge").mkdir(parents=True, exist_ok=True)
        shutil.copy2(v0_checkout / "pilot/charter-blood-contract/spec.charter-v0.json", v0_stage / "judge/spec.charter-v0.json")
        (v0_stage / "judge/README.md").write_text("Withheld judge folder for Charter verification. Not included in builder package.\n", encoding="utf-8")
        v0_ref = v0_stage / "reference"
        v0_ref.mkdir(parents=True, exist_ok=True)
        git_extract(repo, BASELINE_COMMIT, ["cmd/yarrr", "internal"], v0_ref)
        store_go = v0_ref / "internal/store/store.go"
        store_src = store_go.read_text(encoding="utf-8")
        for label, marker in [("schemaDDL", "const schemaDDL = `"), ("blocklist_new_migration_ddl", "`CREATE TABLE blocklist_new (")]:
            si = store_src.index(marker)
            bs = store_src.index("`", si)
            ei = store_src.index("`", bs + 1)
            store_src = store_src[:bs] + f"\"/* stripped ({label}) */\"" + store_src[ei + 1 :]
        store_go.write_text(store_src, encoding="utf-8")
        exp_v0 = run_cmd([
            args.charter_bin, "export",
            str(v0_checkout / "pilot/charter-blood-contract/plan.charter-v0.json"),
            str(v0_checkout / "pilot/charter-blood-contract/spec.charter-v0.json"),
            "--tree", str(v0_stage),
            "--package", str(pkg_v0_dir),
            "--judge", str(judge_v0_dir),
        ])
        assert exp_v0["returncode"] == 0, f"v0 export reconstruct failed: {exp_v0}"
        assert EXPECTED_V0_JUDGE_TREE in exp_v0["stdout"], f"v0 judge tree digest mismatch: {exp_v0['stdout']}"

        # 3. Export v1 builder package & judge tree (refreshes dist/yarrr-blood-builder-package.tar.gz + manifest)
        pkg_v1_dir = tmp / "package_v1"
        judge_v1_dir = tmp / "judge_v1"
        archive_path = dist_dir / "yarrr-blood-builder-package.tar.gz"
        manifest_path = evidence_dir / "builder-package-manifest.json"
        exp_v1 = run_cmd(
            [
                sys.executable,
                str(pilot / "export_builder_package.py"),
                "--repo", str(repo),
                "--charter-bin", args.charter_bin,
                "--spec", "pilot/charter-blood-contract/spec-v1.charter-v0.json",
                "--package-out", str(pkg_v1_dir),
                "--judge-out", str(judge_v1_dir),
                "--archive-out", str(archive_path),
                "--manifest-out", str(manifest_path),
            ],
            env=clean_env,
        )
        assert exp_v1["returncode"] == 0, f"v1 export failed: {exp_v1}"

        # 4. Run ACTUAL `charter ratchet` from v0 -> v1 (ZERO exceptions!)
        ratchet_path = evidence_dir / "ratchet_v0_to_v1.json"
        ratchet_res = run_cmd([
            args.charter_bin, "ratchet",
            str(pilot / "spec.charter-v0.json"),
            str(pilot / "spec-v1.charter-v0.json"),
            "--from", str(judge_v0_dir),
            "--to", str(judge_v1_dir),
            "--scope", ".spec/**",
            "--scope", "contracts/**",
            "--scope", "judge/**",
            "--scope", "toolchain.blood-v0.0.25.json",
            "--from-oracle", str(oracle_v0_dir),
            "--to-oracle", str(oracle_v1_dir),
            "--out", str(ratchet_path),
        ])
        assert ratchet_res["returncode"] == 0, f"charter ratchet v0->v1 failed: {ratchet_res}"
        ratchet_digest = sha256_file(ratchet_path)
        ratchet_doc = json.loads(ratchet_path.read_text(encoding="utf-8"))
        assert ratchet_doc["from_tree"] == EXPECTED_V0_JUDGE_TREE
        assert ratchet_doc["added"] == ["storage_wal_fk_clock_rollback"]
        assert ratchet_doc["exceptions"] == {}

        # 5. Issue v1 Charter Order chained via `--after ratchet_v0_to_v1.json` (all 6 checks fail on empty judge_v1)
        order_v1_path = evidence_dir / "order_rebuild_v1.json"
        order_argv = [
            args.charter_bin, "order", str(judge_v1_dir / "judge/spec.charter-v0.json"),
            "--base", str(judge_v1_dir),
            "--after", str(ratchet_path),
            "--oracle", str(oracle_v1_dir),
            "--edit", "program/**",
            "--release", "off",
            "--isolation", "local",
            "--out", str(order_v1_path),
        ]
        for chk in CHECKS_V1:
            order_argv.extend(["--run", chk])
        order_res = run_cmd(order_argv, env=clean_env)
        assert order_res["returncode"] == 0, f"charter order v1 --after failed: {order_res}"
        order_v1_digest = order_res["stdout"].splitlines()[-1].strip()
        order_v1_doc = json.loads(order_v1_path.read_text(encoding="utf-8"))
        assert order_v1_digest == sha256_file(order_v1_path)
        assert order_v1_doc["ratchet"] == ratchet_digest
        assert all(v == "failed" for v in order_v1_doc["baseline"].values()) and len(order_v1_doc["baseline"]) == 6

        # 6. Negative Controls (NC-1..NC-7)
        neg = {}

        # NC-1: Broken stub candidate (`program/run` exits 1)
        nc1_cand = tmp / "cand_broken_stub"
        shutil.copytree(judge_v1_dir, nc1_cand)
        (nc1_cand / "program").mkdir()
        stub = nc1_cand / "program/run"
        stub.write_text("#!/bin/sh\nexit 1\n", encoding="utf-8")
        stub.chmod(0o755)
        nc1_claim = tmp / "claim_nc1.json"
        nc1_claim.write_text(json.dumps({"charter": "charter/claim/v0", "order": order_v1_digest, "result": "done", "changed_paths": ["program/run"]}), encoding="utf-8")
        nc1_rcpt = tmp / "rcpt_nc1.json"
        nc1_res = run_cmd([
            args.charter_bin, "check", str(order_v1_path), "--digest", order_v1_digest,
            "--base", str(judge_v1_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc1_claim), "--oracle", str(oracle_v1_dir),
            "--isolation", "local", "--receipt", str(nc1_rcpt),
        ])
        nc1_doc = json.loads(nc1_rcpt.read_text(encoding="utf-8"))
        assert nc1_res["returncode"] == 1 and nc1_doc["verdict"] == "rejected" and len(nc1_doc["checks"]) == 6
        neg["NC-1_broken_stub_candidate"] = {"returncode": nc1_res["returncode"], "verdict": nc1_doc["verdict"], "failed_checks": sum(1 for c in nc1_doc["checks"] if c["status"] == "failed")}

        # NC-2: Out-of-scope edit (touching new storage_wal_fk_clock.json vector outside program/**)
        nc2_cand = tmp / "cand_scope_escape"
        shutil.copytree(nc1_cand, nc2_cand)
        with (nc2_cand / ".spec/conformance/vectors/storage_wal_fk_clock.json").open("a", encoding="utf-8") as f:
            f.write("\n")
        nc2_claim = tmp / "claim_nc2.json"
        nc2_claim.write_text(json.dumps({"charter": "charter/claim/v0", "order": order_v1_digest, "result": "done", "changed_paths": ["program/run", ".spec/conformance/vectors/storage_wal_fk_clock.json"]}), encoding="utf-8")
        nc2_rcpt = tmp / "rcpt_nc2.json"
        nc2_res = run_cmd([
            args.charter_bin, "check", str(order_v1_path), "--digest", order_v1_digest,
            "--base", str(judge_v1_dir), "--candidate", str(nc2_cand),
            "--claim", str(nc2_claim), "--oracle", str(oracle_v1_dir),
            "--isolation", "local", "--receipt", str(nc2_rcpt),
        ])
        nc2_doc = json.loads(nc2_rcpt.read_text(encoding="utf-8"))
        assert nc2_res["returncode"] == 1 and nc2_doc["verdict"] == "rejected" and nc2_doc["violations"]
        neg["NC-2_out_of_scope_edit"] = {"returncode": nc2_res["returncode"], "verdict": nc2_doc["verdict"], "violations": nc2_doc["violations"]}

        # NC-3: Claim changed_paths mismatch
        nc3_claim = tmp / "claim_nc3.json"
        nc3_claim.write_text(json.dumps({"charter": "charter/claim/v0", "order": order_v1_digest, "result": "done", "changed_paths": ["program/wrong"]}), encoding="utf-8")
        nc3_rcpt = tmp / "rcpt_nc3.json"
        nc3_res = run_cmd([
            args.charter_bin, "check", str(order_v1_path), "--digest", order_v1_digest,
            "--base", str(judge_v1_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc3_claim), "--oracle", str(oracle_v1_dir),
            "--isolation", "local", "--receipt", str(nc3_rcpt),
        ])
        nc3_doc = json.loads(nc3_rcpt.read_text(encoding="utf-8"))
        assert nc3_res["returncode"] == 1 and nc3_doc["verdict"] == "rejected" and nc3_doc["violations"]
        neg["NC-3_claim_path_mismatch"] = {"returncode": nc3_res["returncode"], "verdict": nc3_doc["verdict"], "violations": nc3_doc["violations"]}

        # NC-4: Wrong order digest
        nc4_claim = tmp / "claim_nc4.json"
        nc4_claim.write_text(json.dumps({"charter": "charter/claim/v0", "order": "sha256:" + "0" * 64, "result": "done", "changed_paths": ["program/run"]}), encoding="utf-8")
        nc4_rcpt = tmp / "rcpt_nc4.json"
        nc4_res = run_cmd([
            args.charter_bin, "check", str(order_v1_path), "--digest", order_v1_digest,
            "--base", str(judge_v1_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc4_claim), "--oracle", str(oracle_v1_dir),
            "--isolation", "local", "--receipt", str(nc4_rcpt),
        ])
        nc4_doc = json.loads(nc4_rcpt.read_text(encoding="utf-8"))
        assert nc4_res["returncode"] == 1 and nc4_doc["verdict"] == "rejected" and nc4_doc["violations"]
        neg["NC-4_wrong_order_digest"] = {"returncode": nc4_res["returncode"], "verdict": nc4_doc["verdict"], "violations": nc4_doc["violations"]}

        # NC-5: Tampered external oracle refused (no receipt written)
        bad_oracle = tmp / "tampered_oracle_v1"
        shutil.copytree(oracle_v1_dir, bad_oracle)
        with (bad_oracle / "check_storage_wal.py").open("a", encoding="utf-8") as f:
            f.write("\n# tampered\n")
        nc5_rcpt = tmp / "rcpt_nc5.json"
        nc5_res = run_cmd([
            args.charter_bin, "check", str(order_v1_path), "--digest", order_v1_digest,
            "--base", str(judge_v1_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc1_claim), "--oracle", str(bad_oracle),
            "--isolation", "local", "--receipt", str(nc5_rcpt),
        ])
        assert nc5_res["returncode"] == 1 and not nc5_rcpt.exists()
        neg["NC-5_tampered_oracle"] = {"returncode": nc5_res["returncode"], "receipt_written": False, "stderr": nc5_res["stderr"]}

        # NC-7: Order `--after ratchet_v0_to_v1.json` with stale v0 judge base refused
        stale_ord_out = tmp / "stale_order.json"
        nc7_argv = [
            args.charter_bin, "order", str(judge_v1_dir / "judge/spec.charter-v0.json"),
            "--base", str(judge_v0_dir),
            "--after", str(ratchet_path),
            "--oracle", str(oracle_v1_dir),
            "--edit", "program/**",
            "--release", "off",
            "--isolation", "local",
            "--out", str(stale_ord_out),
        ]
        for chk in CHECKS_V1:
            nc7_argv.extend(["--run", chk])
        nc7_res = run_cmd(nc7_argv, env=clean_env)
        assert nc7_res["returncode"] == 1 and not stale_ord_out.exists()
        neg["NC-7_ratchet_base_mismatch"] = {"returncode": nc7_res["returncode"], "stderr": nc7_res["stderr"]}

        # 7. Positive Reference Control: exact deployed Go baseline b10df51 at `program/run`
        ref_cand = tmp / "cand_baseline_b10df51_v1"
        shutil.copytree(judge_v1_dir, ref_cand)
        (ref_cand / "program").mkdir()
        build_env = os.environ.copy()
        build_env["CGO_ENABLED"] = "0"
        subprocess.run(
            ["go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w", "-o", str(ref_cand / "program/run"), "./cmd/yarrr"],
            cwd=repo, env=build_env, check=True,
        )
        ref_bin_sha = sha256_file(ref_cand / "program/run")
        ref_claim = tmp / "claim_v1_b10df51.json"
        ref_claim.write_text(json.dumps({
            "charter": "charter/claim/v0",
            "order": order_v1_digest,
            "result": "done",
            "changed_paths": ["program/run"],
        }, indent=2), encoding="utf-8")
        ref_rcpt_path = evidence_dir / "receipt_baseline_b10df51_v1_local_rehearsal.json"
        check_res = run_cmd(
            [
                args.charter_bin, "check", str(order_v1_path), "--digest", order_v1_digest,
                "--base", str(judge_v1_dir), "--candidate", str(ref_cand),
                "--claim", str(ref_claim), "--oracle", str(oracle_v1_dir),
                "--isolation", "local", "--receipt", str(ref_rcpt_path),
            ],
            env=clean_env,
        )
        assert check_res["returncode"] == 0, f"charter check v1 failed: {check_res}"
        rcpt_doc = json.loads(ref_rcpt_path.read_text(encoding="utf-8"))
        rcpt_v1_digest = sha256_file(ref_rcpt_path)
        assert rcpt_doc["verdict"] == "accepted" and len(rcpt_doc["checks"]) == 6 and all(c["status"] == "passed" for c in rcpt_doc["checks"])

        # 8. Bit-exact `charter replay` on v1 receipt
        replay_res = run_cmd(
            [
                args.charter_bin, "replay", str(order_v1_path),
                "--receipt", str(ref_rcpt_path),
                "--digest", order_v1_digest, "--base", str(judge_v1_dir),
                "--candidate", str(ref_cand), "--claim", str(ref_claim),
                "--oracle", str(oracle_v1_dir), "--isolation", "local",
            ],
            env=clean_env,
        )
        assert replay_res["returncode"] == 0, f"charter replay v1 failed: {replay_res}"

        # 9. `charter gate review` (permitted) & `charter gate release` (REFUSED)
        gate_rev = run_cmd([
            args.charter_bin, "gate", "review", str(order_v1_path), str(ref_rcpt_path),
            "--digest", order_v1_digest, "--candidate", str(ref_cand),
        ])
        assert gate_rev["returncode"] == 0, f"charter gate review v1 failed: {gate_rev}"

        gate_rel = run_cmd([
            args.charter_bin, "gate", "release", str(order_v1_path), str(ref_rcpt_path),
            "--digest", order_v1_digest, "--candidate", str(ref_cand),
        ])
        assert gate_rel["returncode"] == 1, f"charter gate release v1 MUST be refused: {gate_rel}"
        neg["NC-6_gate_release_refused"] = {"returncode": gate_rel["returncode"], "stderr": gate_rel["stderr"]}

        manifest_doc = json.loads(manifest_path.read_text(encoding="utf-8"))
        summary = {
            "schema_version": "1.0.0",
            "campaign_id": "yarrr-blood-campaign-1227",
            "contract_version": "v1_storage_ratchet",
            "trust_disclosure": "LOCAL UNSIGNED REHEARSAL ONLY (--isolation local, --release off). Preserves frozen v0 order/receipt intact.",
            "v0_preserved_pins": {
                "v0_contract_commit": V0_CONTRACT_COMMIT,
                "v0_judge_tree": EXPECTED_V0_JUDGE_TREE,
                "v0_oracle_tree": EXPECTED_V0_ORACLE_TREE,
                "v0_order_digest": sha256_file(evidence_dir / "order_rebuild_v0.json"),
                "v0_receipt_digest": sha256_file(evidence_dir / "receipt_baseline_b10df51_local_rehearsal.json"),
            },
            "v1_pins": {
                "baseline_go_commit": BASELINE_COMMIT,
                "baseline_go_binary_sha256": ref_bin_sha,
                "charter_commit": "80f3a519feccaecebd454916d1248a8d78b14ccf",
                "ratchet_v0_to_v1_digest": ratchet_digest,
                "v1_judge_tree": ratchet_doc["to_tree"],
                "v1_oracle_tree": order_v1_doc["oracle"]["tree"],
                "v1_order_digest": order_v1_digest,
                "v1_receipt_digest": rcpt_v1_digest,
                "v1_builder_package_archive_sha256": manifest_doc["builder_package_archive"]["sha256"],
                "v1_builder_package_file_count": manifest_doc["builder_package_archive"]["file_count"],
                "v1_builder_package_export_output": manifest_doc["export_command_output"],
            },
            "charter_lint_v1": lint_res["stdout"],
            "charter_ratchet_added": ratchet_doc["added"],
            "charter_ratchet_exceptions": ratchet_doc["exceptions"],
            "charter_order_v1_baseline_checks": order_v1_doc["baseline"],
            "reference_baseline_b10df51_v1_check": {
                "returncode": check_res["returncode"],
                "verdict": rcpt_doc["verdict"],
                "violations": rcpt_doc["violations"],
                "checks": rcpt_doc["checks"],
            },
            "charter_replay_v1": replay_res,
            "charter_gate_review_v1": gate_rev,
            "negative_controls_v1": neg,
        }
        (evidence_dir / "charter_80f3a519_v1_rehearsal.json").write_text(json.dumps(summary, indent=2) + "\n", encoding="utf-8")
        print(json.dumps(summary, indent=2))
        return 0


if __name__ == "__main__":
    sys.exit(main())
