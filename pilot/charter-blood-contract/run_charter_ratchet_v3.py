#!/usr/bin/env python3
"""
Charter v2 -> v3 Read-Only Adoption Parity Ratchet & Full Verification Rehearsal Runner.

Preserves ALL frozen v0, v1, and v2 artifacts 100% bit-for-bit untouched while executing
pinned Charter CLI `0ec3262c587f96720a99a2dd09d7f642ed94757f` (with native
`shared_contracts` canonical schema disclosure, zero Go reference stripping) to:
  1. Reconstruct exact frozen v2 judge tree (`sha256:856cbda7...`) and v2 oracle tree
     (`sha256:0c1d9137...`) from committed v2 snapshot `c2a3df7beb357fc1ce1ea13098c8066e686cb5ca`.
  2. Export source-only v3 builder package (`dist/yarrr-blood-builder-package-v3.tar.gz`)
     and `judge_v3` tree directly against unmodified Go baseline `b10df515`.
  3. Execute actual `charter ratchet` (v2 -> v3, 0 exceptions) -> `evidence/ratchet_v2_to_v3.json`.
  4. Issue actual `charter order --after ratchet_v2_to_v3.json` -> `evidence/order_rebuild_v3.json`
     (8/8 failed baseline on empty judge_v3).
  5. Run 7 negative controls (NC-1..NC-7) verifying strict rejection / refusal.
  6. Verify positive reference control (exact deployed Go baseline `b10df515` at `program/run`)
     passes 8/8 checks, bit-exact `charter replay`, `charter gate review` (permitted), and
     `charter gate release` (refused).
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
V2_CONTRACT_COMMIT = "c2a3df7beb357fc1ce1ea13098c8066e686cb5ca"
CHARTER_V2_COMMIT = "0ec3262c587f96720a99a2dd09d7f642ed94757f"

EXPECTED_V2_JUDGE_TREE = "sha256:856cbda7b08e60744df4597277ba3f61f3a536e3bdfde746aad5a95d278c4e74"
EXPECTED_V2_ORACLE_TREE = "sha256:0c1d9137f700af5ba052b3adf166a0c8974310fc397df94bf2f0792a9bcc13fa"

FROZEN_PINS = {
    "dist/yarrr-blood-builder-package.tar.gz": "sha256:87e20b5b997947a27498ebc1e3850a5a25db13d0cc08ce57e745d0eb622d12e3",
    "dist/yarrr-blood-builder-package-v2.tar.gz": "sha256:cfe4022ea13543f03ee4170b6856598eb7bff4c7e8e0465252f25b11a03b9c8f",
    "evidence/order_rebuild_v1.json": "sha256:1c0e833d387e0160e44f206bd109a85597e0a2f2de9d582ee443c65f526f99af",
    "evidence/order_rebuild_v2.json": "sha256:64258d90bb633b2daab66af7b3a81bbf4cc0391f193c44b890de0ccd38d59685",
    "evidence/receipt_baseline_b10df51_v1_local_rehearsal.json": "sha256:f8d7172e23bb70500fe76fa331db0e8317a63c3109f5b5d361bba8fa993a481a",
    "evidence/receipt_baseline_b10df51_v2_local_rehearsal.json": "sha256:abf6fd937c53c7301da3d07077088812b0b84527ab7ed78918e8b3bccaf39b67",
    "evidence/receipt_candidate_a3a069a4_v2_local_rehearsal.json": "sha256:3dc7df8f8bc5e51e34d2f5e033db69bcc068123f6cc40779b514259503d9bf5d",
}

CHECKS_V3 = [
    "check_01_interface_auth_mcp_cli",
    "check_02_catalog_naming_profiles_adv",
    "check_03_usenet_unpack_failover_adv",
    "check_04_bt_airvpn_recycle_subtitles_sync",
    "check_05_crash_recovery_adv22_adv23",
    "check_06_storage_wal_fk_clock_rollback",
    "check_07_v2_cli_envelopes_hydration_lease",
    "check_08_v3_readonly_adoption_parity",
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


def verify_frozen_intact(pilot: Path):
    for rel, want in FROZEN_PINS.items():
        got = sha256_file(pilot / rel)
        assert got == want, f"Frozen artifact modified: {rel}: {got} != {want}"


def main() -> int:
    ap = argparse.ArgumentParser(description="Run Charter v2->v3 ratchet, order --after, check, replay, and negative controls")
    ap.add_argument("--repo", default=".", help="Yarrr git repo root")
    ap.add_argument("--charter-bin", required=True, help="Pinned Charter 0ec3262c CLI executable")
    args = ap.parse_args()

    repo = Path(args.repo).resolve()
    pilot = repo / "pilot/charter-blood-contract"
    oracle_v3_dir = pilot / "oracle"
    evidence_dir = pilot / "evidence"
    dist_dir = pilot / "dist"

    verify_frozen_intact(pilot)
    assert subprocess.check_output(["git", "-C", str(repo), "rev-parse", BASELINE_COMMIT], text=True).strip() == BASELINE_COMMIT
    assert subprocess.check_output(["git", "-C", str(repo), "rev-parse", V2_CONTRACT_COMMIT], text=True).strip() == V2_CONTRACT_COMMIT

    with tempfile.TemporaryDirectory(prefix="yarrr-charter-v3-ratchet-") as tmp_s:
        tmp = Path(tmp_s)
        clean_env = {**os.environ, "PYTHONDONTWRITEBYTECODE": "1"}

        # 1. Lint v3 spec
        lint_res = run_cmd([args.charter_bin, "lint", str(pilot / "spec-v3.charter-v0.json")])
        assert lint_res["returncode"] == 0, f"charter lint v3 failed: {lint_res}"

        # 2. Reconstruct exact frozen v2 judge tree and v2 oracle tree from committed v2 snapshot c2a3df7b
        v2_checkout = tmp / "v2_checkout"
        v2_checkout.mkdir()
        git_extract(repo, V2_CONTRACT_COMMIT, ["pilot/charter-blood-contract"], v2_checkout)
        oracle_v2_dir = v2_checkout / "pilot/charter-blood-contract/oracle"

        judge_v2_dir = tmp / "judge_v2"
        judge_v2_dir.mkdir()
        git_extract(repo, BASELINE_COMMIT, [".humans", ".spec"], judge_v2_dir)
        for ov_name in ("spec-overlay", "spec-overlay-v2"):
            ov = v2_checkout / "pilot/charter-blood-contract" / ov_name
            for p in sorted(ov.rglob("*")):
                rel = p.relative_to(ov)
                dst = judge_v2_dir / rel
                if p.is_dir():
                    dst.mkdir(parents=True, exist_ok=True)
                else:
                    dst.parent.mkdir(parents=True, exist_ok=True)
                    shutil.copy2(p, dst)
        shutil.copy2(v2_checkout / "pilot/charter-blood-contract/toolchain.blood-v0.0.25.json", judge_v2_dir / "toolchain.blood-v0.0.25.json")
        (judge_v2_dir / "judge").mkdir(parents=True, exist_ok=True)
        shutil.copy2(v2_checkout / "pilot/charter-blood-contract/spec-v2.charter-v0.json", judge_v2_dir / "judge/spec.charter-v0.json")
        (judge_v2_dir / "judge/README.md").write_text("Withheld judge folder for Charter v2 verification. Not included in builder package.\n", encoding="utf-8")

        # 3. Export v3 builder package & judge_v3 tree via Charter 0ec3262c native shared_contracts (UNMODIFIED Go reference)
        pkg_v3_dir = tmp / "package_v3"
        judge_v3_dir = tmp / "judge_v3"
        archive_v3_path = dist_dir / "yarrr-blood-builder-package-v3.tar.gz"
        manifest_v3_path = evidence_dir / "builder-package-v3-manifest.json"
        exp_v3 = run_cmd(
            [
                sys.executable,
                str(pilot / "export_builder_package_v3.py"),
                "--repo", str(repo),
                "--charter-bin", args.charter_bin,
                "--package-out", str(pkg_v3_dir),
                "--judge-out", str(judge_v3_dir),
                "--archive-out", str(archive_v3_path),
                "--manifest-out", str(manifest_v3_path),
            ],
            env=clean_env,
        )
        assert exp_v3["returncode"] == 0, f"v3 export failed: {exp_v3}"

        # 4. Run ACTUAL `charter ratchet` from v2 -> v3 (ZERO exceptions!)
        ratchet_path = evidence_dir / "ratchet_v2_to_v3.json"
        ratchet_res = run_cmd([
            args.charter_bin, "ratchet",
            str(pilot / "spec-v2.charter-v0.json"),
            str(pilot / "spec-v3.charter-v0.json"),
            "--from", str(judge_v2_dir),
            "--to", str(judge_v3_dir),
            "--scope", ".spec/**",
            "--scope", "contracts/**",
            "--scope", "judge/**",
            "--scope", "toolchain.blood-v0.0.25.json",
            "--from-oracle", str(oracle_v2_dir),
            "--to-oracle", str(oracle_v3_dir),
            "--out", str(ratchet_path),
        ])
        assert ratchet_res["returncode"] == 0, f"charter ratchet v2->v3 failed: {ratchet_res}"
        ratchet_digest = sha256_file(ratchet_path)
        ratchet_doc = json.loads(ratchet_path.read_text(encoding="utf-8"))
        assert ratchet_doc["from_tree"] == EXPECTED_V2_JUDGE_TREE, f"v2 judge tree mismatch: {ratchet_doc['from_tree']} != {EXPECTED_V2_JUDGE_TREE}"
        assert ratchet_doc["added"] == ["v3_readonly_adoption_parity"], f"unexpected ratchet added: {ratchet_doc['added']}"
        assert ratchet_doc["exceptions"] == {}, f"unexpected ratchet exceptions: {ratchet_doc['exceptions']}"

        # 5. Issue v3 Charter Order chained via `--after ratchet_v2_to_v3.json` (all 8 checks fail on empty judge_v3)
        order_v3_path = evidence_dir / "order_rebuild_v3.json"
        order_argv = [
            args.charter_bin, "order", str(judge_v3_dir / "judge/spec.charter-v0.json"),
            "--base", str(judge_v3_dir),
            "--after", str(ratchet_path),
            "--oracle", str(oracle_v3_dir),
            "--edit", "program/**",
            "--release", "off",
            "--isolation", "local",
            "--out", str(order_v3_path),
        ]
        for chk in CHECKS_V3:
            order_argv.extend(["--run", chk])
        order_res = run_cmd(order_argv, env=clean_env)
        assert order_res["returncode"] == 0, f"charter order v3 --after failed: {order_res}"
        order_v3_digest = order_res["stdout"].splitlines()[-1].strip()
        order_v3_doc = json.loads(order_v3_path.read_text(encoding="utf-8"))
        assert order_v3_digest == sha256_file(order_v3_path)
        assert order_v3_doc["ratchet"] == ratchet_digest
        assert all(v == "failed" for v in order_v3_doc["baseline"].values()) and len(order_v3_doc["baseline"]) == 8

        # 6. Negative Controls (NC-1..NC-7)
        neg = {}

        # NC-1: Broken stub candidate (`program/run` exits 1 -> all 8 checks fail)
        nc1_cand = tmp / "cand_broken_stub_v3"
        shutil.copytree(judge_v3_dir, nc1_cand)
        (nc1_cand / "program").mkdir()
        stub = nc1_cand / "program/run"
        stub.write_text("#!/bin/sh\nexit 1\n", encoding="utf-8")
        stub.chmod(0o755)
        nc1_claim = tmp / "claim_nc1.json"
        nc1_claim.write_text(json.dumps({"charter": "charter/claim/v0", "order": order_v3_digest, "result": "done", "changed_paths": ["program/run"]}), encoding="utf-8")
        nc1_rcpt = tmp / "rcpt_nc1.json"
        nc1_res = run_cmd([
            args.charter_bin, "check", str(order_v3_path), "--digest", order_v3_digest,
            "--base", str(judge_v3_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc1_claim), "--oracle", str(oracle_v3_dir),
            "--isolation", "local", "--receipt", str(nc1_rcpt),
        ])
        nc1_doc = json.loads(nc1_rcpt.read_text(encoding="utf-8"))
        assert nc1_res["returncode"] == 1 and nc1_doc["verdict"] == "rejected" and len(nc1_doc["checks"]) == 8
        neg["NC-1_broken_stub_candidate"] = {"returncode": nc1_res["returncode"], "verdict": nc1_doc["verdict"], "failed_checks": sum(1 for c in nc1_doc["checks"] if c["status"] == "failed")}

        # NC-2: Out-of-scope edit (touching v3 vector outside program/**)
        nc2_cand = tmp / "cand_scope_escape_v3"
        shutil.copytree(nc1_cand, nc2_cand)
        with (nc2_cand / ".spec/conformance/vectors/v3_readonly_adoption_parity.json").open("a", encoding="utf-8") as f:
            f.write("\n")
        nc2_claim = tmp / "claim_nc2.json"
        nc2_claim.write_text(json.dumps({"charter": "charter/claim/v0", "order": order_v3_digest, "result": "done", "changed_paths": ["program/run", ".spec/conformance/vectors/v3_readonly_adoption_parity.json"]}), encoding="utf-8")
        nc2_rcpt = tmp / "rcpt_nc2.json"
        nc2_res = run_cmd([
            args.charter_bin, "check", str(order_v3_path), "--digest", order_v3_digest,
            "--base", str(judge_v3_dir), "--candidate", str(nc2_cand),
            "--claim", str(nc2_claim), "--oracle", str(oracle_v3_dir),
            "--isolation", "local", "--receipt", str(nc2_rcpt),
        ])
        nc2_doc = json.loads(nc2_rcpt.read_text(encoding="utf-8"))
        assert nc2_res["returncode"] == 1 and nc2_doc["verdict"] == "rejected" and nc2_doc["violations"]
        neg["NC-2_out_of_scope_edit"] = {"returncode": nc2_res["returncode"], "verdict": nc2_doc["verdict"], "violations": nc2_doc["violations"]}

        # NC-3: Claim changed_paths mismatch
        nc3_claim = tmp / "claim_nc3.json"
        nc3_claim.write_text(json.dumps({"charter": "charter/claim/v0", "order": order_v3_digest, "result": "done", "changed_paths": ["program/wrong"]}), encoding="utf-8")
        nc3_rcpt = tmp / "rcpt_nc3.json"
        nc3_res = run_cmd([
            args.charter_bin, "check", str(order_v3_path), "--digest", order_v3_digest,
            "--base", str(judge_v3_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc3_claim), "--oracle", str(oracle_v3_dir),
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
            args.charter_bin, "check", str(order_v3_path), "--digest", order_v3_digest,
            "--base", str(judge_v3_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc4_claim), "--oracle", str(oracle_v3_dir),
            "--isolation", "local", "--receipt", str(nc4_rcpt),
        ])
        nc4_doc = json.loads(nc4_rcpt.read_text(encoding="utf-8"))
        assert nc4_res["returncode"] == 1 and nc4_doc["verdict"] == "rejected" and nc4_doc["violations"]
        neg["NC-4_wrong_order_digest"] = {"returncode": nc4_res["returncode"], "verdict": nc4_doc["verdict"], "violations": nc4_doc["violations"]}

        # NC-5: Tampered external oracle refused
        bad_oracle = tmp / "tampered_oracle_v3"
        shutil.copytree(oracle_v3_dir, bad_oracle)
        with (bad_oracle / "check_v3_readonly_adoption_parity.py").open("a", encoding="utf-8") as f:
            f.write("\n# tampered\n")
        nc5_rcpt = tmp / "rcpt_nc5.json"
        nc5_res = run_cmd([
            args.charter_bin, "check", str(order_v3_path), "--digest", order_v3_digest,
            "--base", str(judge_v3_dir), "--candidate", str(nc1_cand),
            "--claim", str(nc1_claim), "--oracle", str(bad_oracle),
            "--isolation", "local", "--receipt", str(nc5_rcpt),
        ])
        assert nc5_res["returncode"] == 1 and not nc5_rcpt.exists()
        neg["NC-5_tampered_oracle"] = {"returncode": nc5_res["returncode"], "receipt_written": False, "stderr": nc5_res["stderr"]}

        # NC-7: Order `--after ratchet_v2_to_v3.json` with stale v2 judge base refused
        stale_ord_out = tmp / "stale_order_v3.json"
        nc7_argv = [
            args.charter_bin, "order", str(judge_v3_dir / "judge/spec.charter-v0.json"),
            "--base", str(judge_v2_dir),
            "--after", str(ratchet_path),
            "--oracle", str(oracle_v3_dir),
            "--edit", "program/**",
            "--release", "off",
            "--isolation", "local",
            "--out", str(stale_ord_out),
        ]
        for chk in CHECKS_V3:
            nc7_argv.extend(["--run", chk])
        nc7_res = run_cmd(nc7_argv, env=clean_env)
        assert nc7_res["returncode"] == 1 and not stale_ord_out.exists()
        neg["NC-7_ratchet_base_mismatch"] = {"returncode": nc7_res["returncode"], "stderr": nc7_res["stderr"]}

        # 7. Positive Reference Control: exact deployed Go baseline b10df515 at `program/run` (8/8 PASS)
        ref_cand = tmp / "cand_baseline_b10df51_v3"
        shutil.copytree(judge_v3_dir, ref_cand)
        (ref_cand / "program").mkdir()
        build_env = os.environ.copy()
        build_env["CGO_ENABLED"] = "0"
        subprocess.run(
            ["go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w", "-o", str(ref_cand / "program/run"), "./cmd/yarrr"],
            cwd=repo, env=build_env, check=True,
        )
        ref_bin_sha = sha256_file(ref_cand / "program/run")
        ref_claim = tmp / "claim_v3_b10df51.json"
        ref_claim.write_text(json.dumps({
            "charter": "charter/claim/v0",
            "order": order_v3_digest,
            "result": "done",
            "changed_paths": ["program/run"],
        }, indent=2), encoding="utf-8")
        ref_rcpt_path = evidence_dir / "receipt_baseline_b10df51_v3_local_rehearsal.json"
        check_res = run_cmd(
            [
                args.charter_bin, "check", str(order_v3_path), "--digest", order_v3_digest,
                "--base", str(judge_v3_dir), "--candidate", str(ref_cand),
                "--claim", str(ref_claim), "--oracle", str(oracle_v3_dir),
                "--isolation", "local", "--receipt", str(ref_rcpt_path),
            ],
            env=clean_env,
        )
        assert check_res["returncode"] == 0, f"charter check v3 failed: {check_res}"
        rcpt_doc = json.loads(ref_rcpt_path.read_text(encoding="utf-8"))
        rcpt_v3_digest = sha256_file(ref_rcpt_path)
        assert rcpt_doc["verdict"] == "accepted" and len(rcpt_doc["checks"]) == 8 and all(c["status"] == "passed" for c in rcpt_doc["checks"])

        # 8. Bit-exact `charter replay` on v3 receipt
        replay_res = run_cmd(
            [
                args.charter_bin, "replay", str(order_v3_path),
                "--receipt", str(ref_rcpt_path),
                "--digest", order_v3_digest, "--base", str(judge_v3_dir),
                "--candidate", str(ref_cand), "--claim", str(ref_claim),
                "--oracle", str(oracle_v3_dir), "--isolation", "local",
            ],
            env=clean_env,
        )
        assert replay_res["returncode"] == 0, f"charter replay v3 failed: {replay_res}"

        # 9. `charter gate review` (permitted) & `charter gate release` (REFUSED)
        gate_rev = run_cmd([
            args.charter_bin, "gate", "review", str(order_v3_path), str(ref_rcpt_path),
            "--digest", order_v3_digest, "--candidate", str(ref_cand),
        ])
        assert gate_rev["returncode"] == 0, f"charter gate review v3 failed: {gate_rev}"

        gate_rel = run_cmd([
            args.charter_bin, "gate", "release", str(order_v3_path), str(ref_rcpt_path),
            "--digest", order_v3_digest, "--candidate", str(ref_cand),
        ])
        assert gate_rel["returncode"] == 1, f"charter gate release v3 MUST be refused: {gate_rel}"
        neg["NC-6_gate_release_refused"] = {"returncode": gate_rel["returncode"], "stderr": gate_rel["stderr"]}

        verify_frozen_intact(pilot)
        manifest_v3_doc = json.loads(manifest_v3_path.read_text(encoding="utf-8"))
        summary = {
            "schema_version": "1.0.0",
            "campaign_id": "yarrr-blood-campaign-1227",
            "contract_version": "v3_readonly_adoption_parity",
            "trust_disclosure": "LOCAL UNSIGNED REHEARSAL ONLY (--isolation local, --release off). Charter 0ec3262c refuses signing in local mode. Preserves frozen v0, v1, and v2 archives/orders/receipts bit-for-bit untouched.",
            "v2_preserved_pins": {
                "v2_contract_commit": V2_CONTRACT_COMMIT,
                "v2_judge_tree": EXPECTED_V2_JUDGE_TREE,
                "v2_oracle_tree": EXPECTED_V2_ORACLE_TREE,
                "v2_builder_package_archive_sha256": FROZEN_PINS["dist/yarrr-blood-builder-package-v2.tar.gz"],
                "v2_order_digest": FROZEN_PINS["evidence/order_rebuild_v2.json"],
                "v2_baseline_receipt_digest": FROZEN_PINS["evidence/receipt_baseline_b10df51_v2_local_rehearsal.json"],
                "v2_candidate_a3a069a4_receipt_digest": FROZEN_PINS["evidence/receipt_candidate_a3a069a4_v2_local_rehearsal.json"],
            },
            "v3_pins": {
                "baseline_go_commit": BASELINE_COMMIT,
                "baseline_go_binary_sha256": ref_bin_sha,
                "charter_commit": CHARTER_V2_COMMIT,
                "native_shared_contracts_zero_reference_stripping": True,
                "ratchet_v2_to_v3_digest": ratchet_digest,
                "v3_judge_tree": ratchet_doc["to_tree"],
                "v3_oracle_tree": order_v3_doc["oracle"]["tree"],
                "v3_order_digest": order_v3_digest,
                "v3_receipt_digest": rcpt_v3_digest,
                "v3_builder_package_archive_path": "pilot/charter-blood-contract/dist/yarrr-blood-builder-package-v3.tar.gz",
                "v3_builder_package_archive_sha256": manifest_v3_doc["builder_package_archive"]["sha256"],
                "v3_builder_package_archive_bytes": manifest_v3_doc["builder_package_archive"]["size_bytes"],
                "v3_builder_package_file_count": manifest_v3_doc["builder_package_archive"]["file_count"],
                "v3_builder_package_export_output": manifest_v3_doc["export_command_output"],
            },
            "charter_lint_v3": lint_res["stdout"],
            "charter_ratchet_added": ratchet_doc["added"],
            "charter_ratchet_exceptions": ratchet_doc["exceptions"],
            "charter_order_v3_baseline_checks": order_v3_doc["baseline"],
            "reference_baseline_b10df51_v3_check": {
                "returncode": check_res["returncode"],
                "verdict": rcpt_doc["verdict"],
                "violations": rcpt_doc["violations"],
                "checks": rcpt_doc["checks"],
            },
            "charter_replay_v3": replay_res,
            "charter_gate_review_v3": gate_rev,
            "negative_controls_v3": neg,
        }
        (evidence_dir / "charter_0ec3262c_v3_rehearsal.json").write_text(json.dumps(summary, indent=2) + "\n", encoding="utf-8")
        print(json.dumps(summary, indent=2))
        return 0


if __name__ == "__main__":
    sys.exit(main())
