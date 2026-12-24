#!/usr/bin/env python3
"""
Mechanical Diff-Scope, Forbidden-Path, and Pin-Freshness Guard.
Fails hard if an Implementation Worker modifies .humans/, .spec/, any path
outside the Work Order's write_scope, or executes against a STALE pin hash.
"""

import argparse
import json
from pathlib import Path
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import pin  # noqa: E402

REPO_ROOT = Path(__file__).resolve().parents[2]


def changed_files(base_ref: str | None) -> list[str]:
    paths: set[str] = set()
    if base_ref:
        proc = subprocess.run(
            ["git", "diff", "--name-only", base_ref],
            cwd=REPO_ROOT, capture_output=True, text=True, check=True,
        )
        for line in proc.stdout.splitlines():
            if line.strip():
                paths.add(line.strip())
    proc = subprocess.run(
        ["git", "status", "--porcelain=v1", "-uall"],
        cwd=REPO_ROOT, capture_output=True, text=True, check=True,
    )
    for line in proc.stdout.splitlines():
        if not line:
            continue
        entry = line[3:]
        if " -> " in entry:
            old_p, new_p = entry.split(" -> ", 1)
            paths.add(old_p.strip())
            paths.add(new_p.strip())
        else:
            paths.add(entry.strip())
    return sorted(paths)


def matches_prefix(path: str, patterns: list[str]) -> bool:
    for pat in patterns:
        if pat.endswith("/"):
            if path.startswith(pat):
                return True
        else:
            if path == pat:
                return True
    return False


def main():
    ap = argparse.ArgumentParser(description="Verify git diff against a pinned Work Order.")
    ap.add_argument("--order", required=True, help="Path to pinned Work Order JSON in .work/orders/")
    ap.add_argument("--base", default=None, help="Optional base git ref to diff against in addition to working tree")
    args = ap.parse_args()

    order_path = Path(args.order)
    if not order_path.is_absolute():
        order_path = REPO_ROOT / order_path
    order = json.loads(order_path.read_text(encoding="utf-8"))

    pins = pin.compute_pins(REPO_ROOT)
    violations: list[str] = []

    if order.get("humans_sha") != pins["humans_sha"]:
        violations.append(f"STALE_WORK_ORDER: humans_sha mismatch (order={order.get('humans_sha')}, live={pins['humans_sha']})")
    if order.get("spec_sha") != pins["spec_sha"]:
        violations.append(f"STALE_WORK_ORDER: spec_sha mismatch (order={order.get('spec_sha')}, live={pins['spec_sha']})")

    forbidden = list(set(order.get("forbidden_paths", []) + [".humans/", ".spec/"]))
    write_scope = order.get("write_scope", [])
    touched = changed_files(args.base)

    for rel in touched:
        if rel.startswith(".work/"):
            continue
        if matches_prefix(rel, forbidden):
            violations.append(f"FORBIDDEN_PATH_MODIFIED: {rel}")
        elif not matches_prefix(rel, write_scope):
            violations.append(f"OUT_OF_WRITE_SCOPE: {rel} (allowed: {write_scope})")

    report = {
        "order_id": order.get("order_id"),
        "status": "PASS" if not violations else "FAIL",
        "touched_files": touched,
        "violations": violations,
    }
    print(json.dumps(report, indent=2))
    if violations:
        sys.exit(1)


if __name__ == "__main__":
    main()
