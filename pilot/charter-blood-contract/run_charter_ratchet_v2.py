#!/usr/bin/env python3
"""
Charter v1 -> v2 Contract Clarification Ratchet & Full Verification Rehearsal Runner.

Preserves ALL frozen v0 and v1 artifacts 100% bit-for-bit untouched while executing
pinned Charter CLI `0ec3262c587f96720a99a2dd09d7f642ed94757f` (with native
`shared_contracts` canonical schema disclosure, zero Go reference stripping) to:
  1. Reconstruct exact frozen v1 judge tree (`sha256:74c3b801...`) and v1 oracle tree
     (`sha256:f8eb2d6f...`) from committed v1 snapshot `d8949f68ddd5e4b1a99bcf2b8b7349000d51da1d`.
  2. Export source-only v2 builder package (`dist/yarrr-blood-builder-package-v2.tar.gz`)
     and `judge_v2` tree directly against unmodified Go baseline `b10df51`.
  3. Execute actual `charter ratchet` (v1 -> v2, 0 exceptions) -> `evidence/ratchet_v1_to_v2.json`.
  4. Issue actual `charter order --after ratchet_v1_to_v2.json` -> `evidence/order_rebuild_v2.json`
     (7/7 failed baseline on empty judge_v2).
  5. Run 7 negative controls (NC-1..NC-7) verifying strict rejection / refusal.
  6. Verify positive reference control (exact deployed Go baseline `b10df51`) passes 7/7 checks,
     bit-exact `charter replay`, `charter gate review` (permitted), and `charter gate release` (refused).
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
V1_CONTRACT_COMMIT = "d8949f68ddd5e4b1a99bcf2b8b7349000d51da1d"
CHARTER_V2_COMMIT = "0ec3262c587f96720a99a2dd09d7f642ed94757f"

EXPECTED_V1_JUDGE_TREE = "sha256:74c3b801b22e46b7c363482557f68863c5689617820fbd3e12000e62e6bd953d"
EXPECTED_V1_ORACLE_TREE = "sha256:f8eb2d6f881ae5b64669f9d875a5e820f176e2c5b47f5f50cdcab445903f366d"
EXPECTED_V1_ARCHIVE_SHA = "sha256:87e20b5b997947a27498ebc1e3850a5a25db13d0cc08ce57e745d0eb622d12e3"
EXPECTED_V1_ORDER_SHA = "sha256:1c0e833d387e0160e44f206bd109a85597e0a2f2de9d582ee443c65f526f99af"
EXPECTED_V1_RECEIPT_SHA = "sha256:f8d7172e23bb70500fe76fa331db0e8317a63c3109f5b5d361bba8fa993a481a"

CHECKS_V2 = [
    "check_01_interface_auth_mcp_cli",
    "check_02_catalog_naming_profiles_adv",
    "check_03_usenet_unpack_failover_adv",
    "check_04_bt_airvpn_recycle_subtitles_sync",
    "check_05_crash_recovery_adv22_adv23",
    "check_06_storage_wal_fk_clock_rollback",
    "check_07_v2_cli_envelopes_hydration_lease",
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


def verify_v1_frozen_intact(pilot: Path):
    assert sha256_file(pilot / "dist/yarrr-blood-builder-package.tar.gz") == EXPECTED_V1_ARCHIVE_SHA
    assert sha256_file(pilot / "evidence/order_rebuild_v1.json") == EXPECTED_V1_ORDER_SHA
    assert sha256_file(pilot / "evidence/receipt_baseline_b10df51_v1_local_rehearsal.json") == EXPECTED_V1_RECEIPT_SHA


def main() -> int:
    ap = argparse.ArgumentParser(description="Run Charter v1->v2 ratchet, order --after, check, replay, and negative controls")
    ap.add_argument("--repo", default=".", help="Yarrr git repo root")
    ap.add_argument("--charter-bin", required=True, help="Pinned Charter 0ec3262c CLI executable")
    args = ap.parse_args()

    repo = Path(args.repo).resolve()
    pilot = repo / "pilot/charter-blood-contract"
    oracle_v2_dir = pilot / "oracle"
    evidence_dir = pilot / "evidence"
    dist_dir = pilot / "dist"

    verify_v1_frozen_intact(pilot)
    assert subprocess.check_output(["git", "-C", str(repo), "rev-parse", BASELINE_COMMIT], text=True).strip() == BASELINE_COMMIT
    assert subprocess.check_output(["git", "-C", str(repo), "rev-parse", V1_CONTRACT_COMMIT], text=True).strip() == V1_CONTRACT_COMMIT

    with tempfile.TemporaryDirectory(prefix="yarrr-charter-v2-ratchet-") as tmp_s:
        tmp = Path(tmp_s)
        clean_env = {**os.environ, "PYTHONDONTWRITEBYTECODE": "1"}

        # 1. Lint v2 spec
        lint_res = run_cmd([args.charter_bin, "lint", str(pilot / "spec-v2.charter-v0.json")])
        assert lint_res["returncode"] == 0, f"charter lint v2 failed: {lint_res}"

        # 2. Reconstruct exact frozen v1 judge tree and v1 oracle tree from committed v1 snapshot d8949f68
        v1_checkout = tmp / "v1_checkout"
        v1_checkout.mkdir()
        git_extract(repo, V1_CONTRACT_COMMIT, ["pilot/charter-blood-contract"], v1_checkout)
        oracle_v1_dir = v1_checkout / "pilot/charter-blood-contract/oracle"

        judge_v1_dir = tmp / "judge_v1"
        judge_v1_dir.mkdir()
        git_extract(repo, BASELINE_COMMIT, [".humans", ".spec"], judge_v1_dir)
        v1_overlay = v1_checkout / "pilot/charter-blood-contract/spec-overlay"
        for p in sorted(v1_overlay.rglob("*")):
            rel = p.relative_to(v1_overlay)
            dst = judge_v1_dir / rel
            if p.is_dir():
                dst.mkdir(parents=True, exist_ok=True)
            else:
                dst.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(p, dst)
        shutil.copy2(v1_checkout / "pilot/charter-blood-contract/toolchain.blood-v0.0.25.json", judge_v1_dir / "toolchain.blood-v0.0.25.json")
        (judge_v1_dir / "judge").mkdir(parents=True, exist_ok=True)
        shutil.copy2(v1_checkout / "pilot/charter-blood-contract/spec-v1.charter-v0.json", judge_v1_dir / "judge/spec.charter-v0.json")
        (judge_v1_dir / "judge/README.md").write_text("Withheld judge folder for Charter verification. Not included in builder package.\n", encoding="utf-8")

        # 3. Export v2 builder package & judge_v2 tree via Charter 0ec3262c native shared_contracts (UNMODIFIED Go reference!)
        pkg_v2_dir = tmp / "package_v2"
        judge_v2_dir = tmp / "judge_v2"
        archive_v2_path = dist_dir / "yarrr-blood-builder-package-v2.tar.gz"
        manifest_v2_path = evidence_dir / "builder-package-v2-manifest.json"
        exp_v2 = run_cmd(
            [
                sys.executable,
                str(pilot / "export_builder_package_v2.py"),
                "--repo", str(repo),
                "--charter-bin", args.charter_bin,
                "--package-out", str(pkg_v2_dir),
                "--judge-out", str(judge_v2_dir),
                "--archive-out", str(archive_v2_path),
                "--manifest-out", str(manifest_v2_path),
            ],
            env=clean_env,
        )
        assert exp_v2["returncode"] == 0, f"v2 export failed: {exp_v2}"

        # 4. Run ACTUAL `charter ratchet` from v1 -> v2 (ZERO exceptions!)
        ratchet_path = evidence_dir / "ratchet_v1_to_v2.json"
        ratchet_res = run_cmd([
            args.charter_bin, "ratchet",
            str(pilot / "spec-v1.charter-v0.json"),
            str(pilot / "spec-v2.charter-v0.json"),
            "--from", str(judge_v1_dir),
            "--to", str(judge_v2_dir),
            "--scope", ".spec/**",
            "--scope", "contracts/**",
            "--scope", "judge/**",
            "--scope", "toolchain.blood-v0.0.25.json",
            "--from-oracle", str(oracle_v1_dir),
            "--to-oracle", str(oracle_v2_dir),
            "--out", str(ratchet_path),
        ])
        assert ratchet_res["returncode"] == 0, f"charter ratchet v1->v2 failed: {ratchet_res}"
        ratchet_digest = sha256_file(ratchet_path)
        ratchet_doc = json.loads(ratchet_path.read_text(encoding="utf-8"))
        assert ratchet_doc["from_tree"] == EXPECTED_V1_JUDGE_TREE, f"v1 judge tree mismatch: {ratchet_doc['from_tree']} != {EXPECTED_V1_JUDGE_TREE}"
        assert ratchet_doc["added"] == ["v2_cli_envelopes_hydration_lease"]
        assert ratchet_doc["exceptions"] == {}

        # 5. Issue v2 Charter Order chained via `--after ratchet_v1_to_v2.json` (all 7 checks fail on empty judge_v2)
        order_v2_path = evidence_dir / "order_rebuild_v2.json"
        order_argv = [
            args.charter_bin, "order", str(judge_v2_dir / "judge/spec.charter-v0.json"),
            "--base", str(judge_v2_dir),
            "--after", str(ratchet_path),
            "--oracle", str(oracle_v2_dir),
            "--edit", "program/**",
            "--release", "off",
            "--isolation", "local",
            "--out", str(order_v2_path),
        ]
        for chk in CHECKS_V2:
            order_argv.extend(["--run", chk])
        order_res = run_cmd(order_argv, env=clean_env)
        assert order_res["returncode"] == 0, f"charter order v2 --after failed: {order_res}"
        order_v2_digest = order_res["stdout"].splitlines()[-1].strip()
        order_v2_doc = json.loads(order_v2_path.read_text(encoding="utf-8"))
        assert order_v2_digest == sha256_file(order_v2_path)
        assert order_v2_doc["ratchet"] == ratchet_digest
        assert all(v == "failed" for v in order_v2_doc["baseline"].values()) and len(order_v2_doc["baseline"]) == 7

        # 6. Negative Controls (NC-1..NC-7)
        neg = {}

        # NC-1: Broken stub candidate (`program/run` exits 1 -> all 7 checks fail)
        nc1_cand = tmp / "cand_broken_stub_v2"
        shutil.copytree(judge_v2_dir, nc1_cand)
        (nc1_cand / "program").mkdir()
        stub = nc1_cand / "program/run"
        stub.write_text("#!/bin/sh\nexit 1\n", encoding="utf-8")
        stub.chmod(0o755)
        nc1_claim = tmp / "claim_nc1.json"
        nc1_claim.write_text(json.dumps({"charter": "charter/claim/v0", "order": order_v2_digest, "result": "done", "changed_paths": ["program/run"]}), encoding="utf-8")
        nc1_rcpt = tmp / "rcpt_nc1.json"
        nc1_res = run_cmd([
            args.charter_bin, "check", str(order_v2_path), "--digest", order_v2_digest,
            "--base", str(judge_v2_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc1_claim), "--oracle", str(oracle_v2_dir),
            "--isolation", "local", "--receipt", str(nc1_rcpt),
        ])
        nc1_doc = json.loads(nc1_rcpt.read_text(encoding="utf-8"))
        assert nc1_res["returncode"] == 1 and nc1_doc["verdict"] == "rejected" and len(nc1_doc["checks"]) == 7
        neg["NC-1_broken_stub_candidate"] = {"returncode": nc1_res["returncode"], "verdict": nc1_doc["verdict"], "failed_checks": sum(1 for c in nc1_doc["checks"] if c["status"] == "failed")}

        # NC-2: Out-of-scope edit (touching v2 vector outside program/**)
        nc2_cand = tmp / "cand_scope_escape_v2"
        shutil.copytree(nc1_cand, nc2_cand)
        with (nc2_cand / ".spec/conformance/vectors/v2_cli_envelopes_hydration_lease.json").open("a", encoding="utf-8") as f:
            f.write("\n")
        nc2_claim = tmp / "claim_nc2.json"
        nc2_claim.write_text(json.dumps({"charter": "charter/claim/v0", "order": order_v2_digest, "result": "done", "changed_paths": ["program/run", ".spec/conformance/vectors/v2_cli_envelopes_hydration_lease.json"]}), encoding="utf-8")
        nc2_rcpt = tmp / "rcpt_nc2.json"
        nc2_res = run_cmd([
            args.charter_bin, "check", str(order_v2_path), "--digest", order_v2_digest,
            "--base", str(judge_v2_dir), "--candidate", str(nc2_cand),
            "--claim", str(nc2_claim), "--oracle", str(oracle_v2_dir),
            "--isolation", "local", "--receipt", str(nc2_rcpt),
        ])
        nc2_doc = json.loads(nc2_rcpt.read_text(encoding="utf-8"))
        assert nc2_res["returncode"] == 1 and nc2_doc["verdict"] == "rejected" and nc2_doc["violations"]
        neg["NC-2_out_of_scope_edit"] = {"returncode": nc2_res["returncode"], "verdict": nc2_doc["verdict"], "violations": nc2_doc["violations"]}

        # NC-3: Claim changed_paths mismatch
        nc3_claim = tmp / "claim_nc3.json"
        nc3_claim.write_text(json.dumps({"charter": "charter/claim/v0", "order": order_v2_digest, "result": "done", "changed_paths": ["program/wrong"]}), encoding="utf-8")
        nc3_rcpt = tmp / "rcpt_nc3.json"
        nc3_res = run_cmd([
            args.charter_bin, "check", str(order_v2_path), "--digest", order_v2_digest,
            "--base", str(judge_v2_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc3_claim), "--oracle", str(oracle_v2_dir),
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
            args.charter_bin, "check", str(order_v2_path), "--digest", order_v2_digest,
            "--base", str(judge_v2_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc4_claim), "--oracle", str(oracle_v2_dir),
            "--isolation", "local", "--receipt", str(nc4_rcpt),
        ])
        nc4_doc = json.loads(nc4_rcpt.read_text(encoding="utf-8"))
        assert nc4_res["returncode"] == 1 and nc4_doc["verdict"] == "rejected" and nc4_doc["violations"]
        neg["NC-4_wrong_order_digest"] = {"returncode": nc4_res["returncode"], "verdict": nc4_doc["verdict"], "violations": nc4_doc["violations"]}

        # NC-5: Tampered external oracle refused
        bad_oracle = tmp / "tampered_oracle_v2"
        shutil.copytree(oracle_v2_dir, bad_oracle)
        with (bad_oracle / "check_v2_contract_clarifications.py").open("a", encoding="utf-8") as f:
            f.write("\n# tampered\n")
        nc5_rcpt = tmp / "rcpt_nc5.json"
        nc5_res = run_cmd([
            args.charter_bin, "check", str(order_v2_path), "--digest", order_v2_digest,
            "--base", str(judge_v2_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc1_claim), "--oracle", str(bad_oracle),
            "--isolation", "local", "--receipt", str(nc5_rcpt),
        ])
        assert nc5_res["returncode"] == 1 and not nc5_rcpt.exists()
        neg["NC-5_tampered_oracle"] = {"returncode": nc5_res["returncode"], "receipt_written": False, "stderr": nc5_res["stderr"]}

        # NC-7: Order `--after ratchet_v1_to_v2.json` with stale v1 judge base refused
        stale_ord_out = tmp / "stale_order_v2.json"
        nc7_argv = [
            args.charter_bin, "order", str(judge_v2_dir / "judge/spec.charter-v0.json"),
            "--base", str(judge_v1_dir),
            "--after", str(ratchet_path),
            "--oracle", str(oracle_v2_dir),
            "--edit", "program/**",
            "--release", "off",
            "--isolation", "local",
            "--out", str(stale_ord_out),
        ]
        for chk in CHECKS_V2:
            nc7_argv.extend(["--run", chk])
        nc7_res = run_cmd(nc7_argv, env=clean_env)
        assert nc7_res["returncode"] == 1 and not stale_ord_out.exists()
        neg["NC-7_ratchet_base_mismatch"] = {"returncode": nc7_res["returncode"], "stderr": nc7_res["stderr"]}

        # 7. Positive Reference Control: exact deployed Go baseline b10df51 at `program/run` (7/7 PASS)
        ref_cand = tmp / "cand_baseline_b10df51_v2"
        shutil.copytree(judge_v2_dir, ref_cand)
        (ref_cand / "program").mkdir()
        build_env = os.environ.copy()
        build_env["CGO_ENABLED"] = "0"
        subprocess.run(
            ["go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w", "-o", str(ref_cand / "program/run"), "./cmd/yarrr"],
            cwd=repo, env=build_env, check=True,
        )
        ref_bin_sha = sha256_file(ref_cand / "program/run")
        ref_claim = tmp / "claim_v2_b10df51.json"
        ref_claim.write_text(json.dumps({
            "charter": "charter/claim/v0",
            "order": order_v2_digest,
            "result": "done",
            "changed_paths": ["program/run"],
        }, indent=2), encoding="utf-8")
        ref_rcpt_path = evidence_dir / "receipt_baseline_b10df51_v2_local_rehearsal.json"
        check_res = run_cmd(
            [
                args.charter_bin, "check", str(order_v2_path), "--digest", order_v2_digest,
                "--base", str(judge_v2_dir), "--candidate", str(ref_cand),
                "--claim", str(ref_claim), "--oracle", str(oracle_v2_dir),
                "--isolation", "local", "--receipt", str(ref_rcpt_path),
            ],
            env=clean_env,
        )
        assert check_res["returncode"] == 0, f"charter check v2 failed: {check_res}"
        rcpt_doc = json.loads(ref_rcpt_path.read_text(encoding="utf-8"))
        rcpt_v2_digest = sha256_file(ref_rcpt_path)
        assert rcpt_doc["verdict"] == "accepted" and len(rcpt_doc["checks"]) == 7 and all(c["status"] == "passed" for c in rcpt_doc["checks"])

        # 8. Bit-exact `charter replay` on v2 receipt
        replay_res = run_cmd(
            [
                args.charter_bin, "replay", str(order_v2_path),
                "--receipt", str(ref_rcpt_path),
                "--digest", order_v2_digest, "--base", str(judge_v2_dir),
                "--candidate", str(ref_cand), "--claim", str(ref_claim),
                "--oracle", str(oracle_v2_dir), "--isolation", "local",
            ],
            env=clean_env,
        )
        assert replay_res["returncode"] == 0, f"charter replay v2 failed: {replay_res}"

        # 9. `charter gate review` (permitted) & `charter gate release` (REFUSED)
        gate_rev = run_cmd([
            args.charter_bin, "gate", "review", str(order_v2_path), str(ref_rcpt_path),
            "--digest", order_v2_digest, "--candidate", str(ref_cand),
        ])
        assert gate_rev["returncode"] == 0, f"charter gate review v2 failed: {gate_rev}"

        gate_rel = run_cmd([
            args.charter_bin, "gate", "release", str(order_v2_path), str(ref_rcpt_path),
            "--digest", order_v2_digest, "--candidate", str(ref_cand),
        ])
        assert gate_rel["returncode"] == 1, f"charter gate release v2 MUST be refused: {gate_rel}"
        neg["NC-6_gate_release_refused"] = {"returncode": gate_rel["returncode"], "stderr": gate_rel["stderr"]}

        verify_v1_frozen_intact(pilot)
        manifest_v2_doc = json.loads(manifest_v2_path.read_text(encoding="utf-8"))
        summary = {
            "schema_version": "1.0.0",
            "campaign_id": "yarrr-blood-campaign-1227",
            "contract_version": "v2_cli_envelopes_hydration_lease",
            "trust_disclosure": "LOCAL UNSIGNED REHEARSAL ONLY (--isolation local, --release off). Charter 0ec3262c refuses signing in local mode. Preserves frozen v0 and v1 archives/orders/receipts bit-for-bit untouched.",
            "v1_preserved_pins": {
                "v1_contract_commit": V1_CONTRACT_COMMIT,
                "v1_judge_tree": EXPECTED_V1_JUDGE_TREE,
                "v1_oracle_tree": EXPECTED_V1_ORACLE_TREE,
                "v1_builder_package_archive_sha256": EXPECTED_V1_ARCHIVE_SHA,
                "v1_order_digest": EXPECTED_V1_ORDER_SHA,
                "v1_receipt_digest": EXPECTED_V1_RECEIPT_SHA,
            },
            "v2_pins": {
                "baseline_go_commit": BASELINE_COMMIT,
                "baseline_go_binary_sha256": ref_bin_sha,
                "charter_commit": CHARTER_V2_COMMIT,
                "native_shared_contracts_zero_reference_stripping": True,
                "ratchet_v1_to_v2_digest": ratchet_digest,
                "v2_judge_tree": ratchet_doc["to_tree"],
                "v2_oracle_tree": order_v2_doc["oracle"]["tree"],
                "v2_order_digest": order_v2_digest,
                "v2_receipt_digest": rcpt_v2_digest,
                "v2_builder_package_archive_path": "pilot/charter-blood-contract/dist/yarrr-blood-builder-package-v2.tar.gz",
                "v2_builder_package_archive_sha256": manifest_v2_doc["builder_package_archive"]["sha256"],
                "v2_builder_package_archive_bytes": manifest_v2_doc["builder_package_archive"]["size_bytes"],
                "v2_builder_package_file_count": manifest_v2_doc["builder_package_archive"]["file_count"],
                "v2_builder_package_export_output": manifest_v2_doc["export_command_output"],
            },
            "charter_lint_v2": lint_res["stdout"],
            "charter_ratchet_added": ratchet_doc["added"],
            "charter_ratchet_exceptions": ratchet_doc["exceptions"],
            "charter_order_v2_baseline_checks": order_v2_doc["baseline"],
            "reference_baseline_b10df51_v2_check": {
                "returncode": check_res["returncode"],
                "verdict": rcpt_doc["verdict"],
                "violations": rcpt_doc["violations"],
                "checks": rcpt_doc["checks"],
            },
            "charter_replay_v2": replay_res,
            "charter_gate_review_v2": gate_rev,
            "negative_controls_v2": neg,
        }
        (evidence_dir / "charter_0ec3262c_v2_rehearsal.json").write_text(json.dumps(summary, indent=2) + "\n", encoding="utf-8")
        print(json.dumps(summary, indent=2))
        return 0


if __name__ == "__main__":
    sys.exit(main())
