#!/usr/bin/env python3
"""Deterministic pin hashing for .humans/ and .spec/ plus prose budget check."""

import hashlib
import json
from pathlib import Path
import sys

REPO_ROOT = Path(__file__).resolve().parents[2]
HUMANS_MAX_BYTES = 20480


def hash_tree(root: Path) -> tuple[str, int, int]:
    if not root.is_dir():
        raise FileNotFoundError(f"Missing directory: {root}")
    h = hashlib.sha256()
    total_bytes = 0
    file_count = 0
    files = sorted(
        p for p in root.rglob("*")
        if p.is_file()
        and not p.name.startswith(".DS_Store")
        and "__pycache__" not in p.parts
        and p.suffix != ".pyc"
    )
    for path in files:
        rel = path.relative_to(root).as_posix()
        data = path.read_bytes()
        total_bytes += len(data)
        file_count += 1
        h.update(rel.encode("utf-8"))
        h.update(b"\x00")
        h.update(str(len(data)).encode("ascii"))
        h.update(b"\x00")
        h.update(data)
        h.update(b"\x00")
    return h.hexdigest(), total_bytes, file_count


def compute_pins(repo_root: Path = REPO_ROOT) -> dict:
    humans_sha, humans_bytes, humans_files = hash_tree(repo_root / ".humans")
    spec_sha, spec_bytes, spec_files = hash_tree(repo_root / ".spec")
    return {
        "humans_sha": humans_sha,
        "humans_bytes": humans_bytes,
        "humans_files": humans_files,
        "humans_within_budget": humans_bytes <= HUMANS_MAX_BYTES,
        "spec_sha": spec_sha,
        "spec_bytes": spec_bytes,
        "spec_files": spec_files,
    }


def main():
    pins = compute_pins()
    print(json.dumps(pins, indent=2))
    if not pins["humans_within_budget"]:
        print(f"ERROR: .humans/ size {pins['humans_bytes']} exceeds {HUMANS_MAX_BYTES} bytes", file=sys.stderr)
        sys.exit(1)


if __name__ == "__main__":
    main()
