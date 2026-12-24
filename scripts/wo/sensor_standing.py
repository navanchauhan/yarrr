#!/usr/bin/env python3
"""
Read-only Standing PRD Sensor for Yarrr.
Checks repository health against .spec/policy.json envelopes (security, performance,
secret hygiene, spec freshness) and sanitizes production repro strings before vector promotion.
"""

import json
from pathlib import Path
import re
import subprocess
import sys

REPO_ROOT = Path(__file__).resolve().parents[2]

SECRET_PATTERNS = [
    (re.compile(r"-----BEGIN (?:OPENSSH |RSA |EC |WIREGUARD )?PRIVATE KEY-----"), "private_key_block"),
    (re.compile(r"ghp_[A-Za-z0-9]{30,}"), "github_pat"),
    (re.compile(r"sk-[A-Za-z0-9]{32,}"), "api_sk_token"),
    (re.compile(r"AIza[0-9A-Za-z_-]{35}"), "google_api_key"),
]


def sanitize_repro_text(raw: str) -> str:
    """Sanitizes sensitive credentials/tokens/IPs before promoting bug repros to .spec/conformance/."""
    s = re.sub(r"(?i)(api[_-]?key|password|private[_-]?key|token|secret|authorization)(\s*[=:]\s*)([^\s,\"'&;]+)", r"\1\2[REDACTED]", raw)
    s = re.sub(r"\b(?:\d{1,3}\.){3}\d{1,3}\b", "192.0.2.1", s)
    return s


def run_sensor() -> dict:
    findings = []

    # 1. Verify .spec/ passes 100%
    proc = subprocess.run(
        [sys.executable, str(REPO_ROOT / "scripts/wo/verify_spec.py")],
        cwd=REPO_ROOT, capture_output=True, text=True, check=False,
    )
    if proc.returncode != 0:
        findings.append({"domain": "reliability", "severity": "high", "message": "verify_spec.py failed", "detail": proc.stderr[:300]})

    # 2. Scan all tracked source & spec files for accidental secret leakage
    git_ls = subprocess.run(["git", "ls-files"], cwd=REPO_ROOT, capture_output=True, text=True, check=True)
    for rel in git_ls.stdout.splitlines():
        p = REPO_ROOT / rel
        if not p.is_file():
            continue
        text = p.read_text(encoding="utf-8", errors="ignore")
        for pat, label in SECRET_PATTERNS:
            if pat.search(text):
                findings.append({"domain": "security", "severity": "critical", "file": rel, "message": f"secret pattern {label} detected"})

    # 3. Verify CGO is not imported anywhere in Go source (standing/performance.md)
    for go_file in REPO_ROOT.rglob("*.go"):
        if ".work" in go_file.parts:
            continue
        txt = go_file.read_text(encoding="utf-8", errors="ignore")
        if 'import "C"' in txt:
            findings.append({"domain": "performance", "severity": "high", "file": str(go_file.relative_to(REPO_ROOT)), "message": 'CGo import "C" violates standing/performance.md'})

    return {
        "status": "PASS" if not findings else "FAIL",
        "findings": findings,
        "sanitizer_self_check": sanitize_repro_text("api_key=abc12345 from 203.0.113.55") == "api_key=[REDACTED] from 192.0.2.1",
    }


def main():
    report = run_sensor()
    print(json.dumps(report, indent=2))
    if report["status"] != "PASS" or not report["sanitizer_self_check"]:
        sys.exit(1)


if __name__ == "__main__":
    main()
