#!/usr/bin/env python3
"""Work-Order emitter, BLOCK emitter, Human Decision Card emitter, and done_gate runner."""

import argparse
from datetime import datetime, timezone
import json
from pathlib import Path
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import pin  # noqa: E402

REPO_ROOT = Path(__file__).resolve().parents[2]
WORK_DIR = REPO_ROOT / ".work"


def now_iso() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def cmd_emit(args):
    policy = json.loads((REPO_ROOT / ".spec/policy.json").read_text(encoding="utf-8"))
    if args.module not in policy["modules"]:
        sys.exit(f"Unknown module '{args.module}'. Known: {sorted(policy['modules'].keys())}")
    mod = policy["modules"][args.module]
    pins = pin.compute_pins(REPO_ROOT)

    gate_names = args.gates or ["spec_verify", "go_build", "go_vet", "go_test_race"]
    done_gate = [policy["done_gates"][g]["command"] for g in gate_names]

    order = {
        "order_id": args.id,
        "module": args.module,
        "title": args.title,
        "humans_sha": pins["humans_sha"],
        "spec_sha": pins["spec_sha"],
        "write_scope": mod["write_scope"],
        "forbidden_paths": policy["forbidden_paths_for_workers"],
        "bound_spec_refs": mod["spec_refs"],
        "done_gate": done_gate,
        "timeout_seconds": args.timeout,
        "created_at": now_iso(),
    }
    out_dir = WORK_DIR / "orders"
    out_dir.mkdir(parents=True, exist_ok=True)
    out_path = out_dir / f"{args.id}.json"
    out_path.write_text(json.dumps(order, indent=2) + "\n", encoding="utf-8")
    print(str(out_path))


def cmd_block(args):
    block = {
        "block_id": args.id,
        "order_id": args.order_id,
        "kind": args.kind,
        "summary": args.summary,
        "spec_ref": args.spec_ref,
        "created_at": now_iso(),
    }
    out_dir = WORK_DIR / "blocks"
    out_dir.mkdir(parents=True, exist_ok=True)
    out_path = out_dir / f"{args.id}.json"
    out_path.write_text(json.dumps(block, indent=2) + "\n", encoding="utf-8")
    print(str(out_path))


def cmd_escalate(args):
    out_dir = WORK_DIR / "escalations"
    out_dir.mkdir(parents=True, exist_ok=True)
    out_path = out_dir / f"{args.id}.md"
    body = f"""# Human Decision Card: {args.id}

**Title:** {args.title}
**Created:** {now_iso()}
**Reason:** {args.reason}

## Options (Choose One in Plain Prose)
1. **Option A (Recommended):** {args.option_a}
2. **Option B:** {args.option_b}
3. **Option C:** {args.option_c}

Once you reply with your choice, I will append a 3-line ruling to `.humans/rulings.md`, update `.spec/`, and resume autonomously.
"""
    out_path.write_text(body, encoding="utf-8")
    print(str(out_path))


def cmd_run_gate(args):
    order_path = Path(args.order)
    if not order_path.is_absolute():
        order_path = REPO_ROOT / order_path
    order = json.loads(order_path.read_text(encoding="utf-8"))

    # 1. Mechanical diff-scope & pin-freshness guard MUST run first
    guard_cmd = [sys.executable, str(REPO_ROOT / "scripts/wo/diff_guard.py"), "--order", str(order_path)]
    if args.base:
        guard_cmd.extend(["--base", args.base])
    guard = subprocess.run(guard_cmd, cwd=REPO_ROOT, text=True)
    if guard.returncode != 0:
        sys.exit(guard.returncode)

    # 2. Execute each done_gate command with hard timeout
    timeout = int(order.get("timeout_seconds", 300))
    for cmd in order["done_gate"]:
        print(f"==> running done_gate: {cmd} (timeout={timeout}s)")
        proc = subprocess.run(cmd, shell=True, cwd=REPO_ROOT, timeout=timeout)
        if proc.returncode != 0:
            sys.exit(proc.returncode)
    print(f"PASS: Work Order {order['order_id']} passed diff-scope guard and all done_gate checks.")


def main():
    ap = argparse.ArgumentParser(description="Yarrr Work-Order CLI")
    sub = ap.add_subparsers(dest="cmd", required=True)

    p_emit = sub.add_parser("emit")
    p_emit.add_argument("--id", required=True)
    p_emit.add_argument("--module", required=True)
    p_emit.add_argument("--title", required=True)
    p_emit.add_argument("--timeout", type=int, default=300)
    p_emit.add_argument("--gates", nargs="*")
    p_emit.set_defaults(func=cmd_emit)

    p_blk = sub.add_parser("block")
    p_blk.add_argument("--id", required=True)
    p_blk.add_argument("--order-id", required=True)
    p_blk.add_argument("--kind", required=True, choices=["spec_gap", "spec_contradiction", "constitutional_conflict", "env_failure"])
    p_blk.add_argument("--summary", required=True)
    p_blk.add_argument("--spec-ref", default="")
    p_blk.set_defaults(func=cmd_block)

    p_esc = sub.add_parser("escalate")
    p_esc.add_argument("--id", required=True)
    p_esc.add_argument("--title", required=True)
    p_esc.add_argument("--reason", required=True)
    p_esc.add_argument("--option-a", required=True)
    p_esc.add_argument("--option-b", required=True)
    p_esc.add_argument("--option-c", required=True)
    p_esc.set_defaults(func=cmd_escalate)

    p_run = sub.add_parser("run-gate")
    p_run.add_argument("--order", required=True)
    p_run.add_argument("--base", default=None)
    p_run.set_defaults(func=cmd_run_gate)

    args = ap.parse_args()
    args.func(args)


if __name__ == "__main__":
    main()
