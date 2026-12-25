#!/usr/bin/env python3
"""Master .spec/ verifier: contracts, SQLite WAL DDL, formal models, twin seeds, conformance, benchmarks."""

import json
from pathlib import Path
import re
import sqlite3
import subprocess
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parent))
import pin  # noqa: E402

REPO_ROOT = Path(__file__).resolve().parents[2]
SECRET_PATTERNS = [
    re.compile(r"-----BEGIN (?:OPENSSH |RSA |EC |WIREGUARD )?PRIVATE KEY-----"),
    re.compile(r"ghp_[A-Za-z0-9]{30,}"),
    re.compile(r"sk-[A-Za-z0-9]{32,}"),
    re.compile(r"AIza[0-9A-Za-z_-]{35}"),
]


def load_json(path: Path):
    with path.open("r", encoding="utf-8") as f:
        return json.load(f)


def check_humans(errors: list[str]):
    required = [
        ".humans/constitution.md",
        ".humans/product.md",
        ".humans/rulings.md",
        ".humans/standing/bugs.md",
        ".humans/standing/security.md",
        ".humans/standing/reliability.md",
        ".humans/standing/performance.md",
    ]
    for rel in required:
        if not (REPO_ROOT / rel).is_file():
            errors.append(f"Missing required human intent file: {rel}")
    pins = pin.compute_pins(REPO_ROOT)
    if not pins["humans_within_budget"]:
        errors.append(f".humans/ exceeds 20 KB budget: {pins['humans_bytes']} bytes")

    gi = REPO_ROOT / ".gitignore"
    if not gi.is_file() or ".work/" not in gi.read_text(encoding="utf-8"):
        errors.append(".work/ must be listed in .gitignore")
    return pins


def check_openapi(errors: list[str]):
    doc = load_json(REPO_ROOT / ".spec/contracts/openapi.json")
    if doc.get("openapi") != "3.1.0":
        errors.append("openapi.json must declare openapi 3.1.0")
    schemes = doc.get("components", {}).get("securitySchemes", {})
    for req in ("ApiKeyAuth", "OAuth2PocketID"):
        if req not in schemes:
            errors.append(f"openapi.json missing securityScheme {req}")
    schemas = doc.get("components", {}).get("schemas", {})
    params = doc.get("components", {}).get("parameters", {})
    op_ids = set()
    paths = doc.get("paths", {})
    if len(paths) < 10:
        errors.append("openapi.json has unexpectedly few paths")
    for path_key, item in paths.items():
        for method, op in item.items():
            if method.lower() not in ("get", "post", "put", "patch", "delete"):
                continue
            oid = op.get("operationId")
            if not oid:
                errors.append(f"openapi.json missing operationId on {method.upper()} {path_key}")
            elif oid in op_ids:
                errors.append(f"Duplicate operationId in openapi.json: {oid}")
            op_ids.add(oid)

    # Verify all local $ref targets resolve
    def check_refs(node):
        if isinstance(node, dict):
            ref = node.get("$ref")
            if isinstance(ref, str) and ref.startswith("#/components/"):
                parts = ref.split("/")
                if parts[2] == "schemas" and parts[3] not in schemas:
                    errors.append(f"Unresolved OpenAPI schema ref: {ref}")
                elif parts[2] == "parameters" and parts[3] not in params:
                    errors.append(f"Unresolved OpenAPI parameter ref: {ref}")
            for v in node.values():
                check_refs(v)
        elif isinstance(node, list):
            for v in node:
                check_refs(v)

    check_refs(doc)


def check_mcp_and_schemas(errors: list[str]):
    mcp = load_json(REPO_ROOT / ".spec/contracts/mcp.schema.json")
    if "oauth2_oidc_pocketid" not in mcp.get("auth", {}).get("modes", []):
        errors.append("mcp.schema.json must include oauth2_oidc_pocketid auth mode")
    if len(mcp.get("tools", [])) < 5:
        errors.append("mcp.schema.json must define core Yarrr tools")

    schema_dir = REPO_ROOT / ".spec/contracts/schemas"
    schema_files = sorted(schema_dir.glob("*.schema.json"))
    if len(schema_files) < 5:
        errors.append("Expected at least 5 JSON Schema files in .spec/contracts/schemas/")
    for sf in schema_files:
        s = load_json(sf)
        if "$schema" not in s or "title" not in s:
            errors.append(f"Invalid JSON Schema header in {sf.relative_to(REPO_ROOT)}")

    # Validate seeded HD 2GB/hr profile against required keys & owner rulings
    prof_vec = load_json(REPO_ROOT / ".spec/conformance/vectors/profile_hd_2gb_hr.json")
    prof = prof_vec.get("default_profile", {})
    prof_schema = load_json(schema_dir / "media_profile.schema.json")
    for req in prof_schema["required"]:
        if req not in prof:
            errors.append(f"Default profile missing required key '{req}'")
    if prof.get("auto_upgrade") is not False:
        errors.append("Default profile HD 2GB/hr must have auto_upgrade=false")
    if prof.get("size_caps_mb_per_min", {}).get("movie") != 33.3:
        errors.append("Default profile movie size cap must be 33.3 MB/min")
    if prof.get("size_caps_mb_per_min", {}).get("series") != 25.0:
        errors.append("Default profile TV size cap must be 25.0 MB/min")
    if prof.get("extensions") != {"codec_scores": {}, "hdr_scores": {}, "audio_scores": {}}:
        errors.append("v1 codec/HDR/audio scoring extensions must be empty by default")


def check_sqlite_ddl(errors: list[str]):
    ddl_path = REPO_ROOT / ".spec/contracts/schema.sql"
    ddl = ddl_path.read_text(encoding="utf-8")
    with tempfile.TemporaryDirectory() as tmp:
        db_path = Path(tmp) / "verify.sqlite"
        conn = sqlite3.connect(db_path)
        try:
            mode = conn.execute("PRAGMA journal_mode = WAL;").fetchone()[0]
            if str(mode).lower() != "wal":
                errors.append(f"SQLite failed to enter WAL mode (got {mode})")
            conn.execute("PRAGMA foreign_keys = ON;")
            conn.executescript(ddl)

            integrity = conn.execute("PRAGMA integrity_check;").fetchone()[0]
            if integrity != "ok":
                errors.append(f"SQLite integrity_check failed: {integrity}")
            fk = conn.execute("PRAGMA foreign_key_check;").fetchall()
            if fk:
                errors.append(f"SQLite foreign_key_check failed: {fk}")

            # Verify CHECK constraint enforcement on bad protocol
            try:
                conn.execute(
                    "INSERT INTO downloads(id, protocol, release_id, release_title, status) "
                    "VALUES ('d1', 'ftp', 'r1', 'Bad', 'queued')"
                )
                errors.append("SQLite CHECK constraint failed to reject invalid protocol 'ftp'")
            except sqlite3.IntegrityError:
                pass

            # Verify CHECK constraint on recycle retention >= 1
            try:
                conn.execute(
                    "INSERT INTO root_folders(id, media_type, path, recycle_path, recycle_retention_days) "
                    "VALUES ('rf1', 'movie', '/movies', '/movies/.recycle', 0)"
                )
                errors.append("SQLite CHECK constraint failed to reject recycle_retention_days=0")
            except sqlite3.IntegrityError:
                pass
        finally:
            conn.close()


def check_formal_models(errors: list[str]):
    model_results = []
    for model_py in sorted((REPO_ROOT / ".spec/models").glob("*.py")):
        proc = subprocess.run(
            [sys.executable, str(model_py)],
            capture_output=True,
            text=True,
            timeout=30,
            check=False,
        )
        if proc.returncode != 0:
            errors.append(f"Formal model {model_py.name} FAILED: {proc.stdout} {proc.stderr}")
            continue
        res = json.loads(proc.stdout)
        if res.get("status") != "PASS":
            errors.append(f"Formal model {model_py.name} did not PASS: {res}")
        model_results.append(res)
    if len(model_results) < 3:
        errors.append("Expected 3 formal models in .spec/models/")
    return model_results


def check_twins_conformance_policy(errors: list[str]):
    policy = load_json(REPO_ROOT / ".spec/policy.json")
    bench = load_json(REPO_ROOT / ".spec/benchmarks/thresholds.json")
    perf_env = policy["standing_envelopes"]["performance"]
    if bench["gates"]["read_api_p95_ms_max"] != perf_env["max_p95_read_api_ms"]:
        errors.append("benchmarks/thresholds.json out of sync with policy.json max_p95_read_api_ms")
    if bench["gates"]["idle_rss_mb_max"] != perf_env["max_idle_rss_mb"]:
        errors.append("benchmarks/thresholds.json out of sync with policy.json max_idle_rss_mb")

    twins_manifest = load_json(REPO_ROOT / ".spec/twins/manifest.json")
    for twin in twins_manifest.get("twins", []):
        sf = REPO_ROOT / twin["seed_file"]
        if not sf.is_file():
            errors.append(f"Missing twin seed file: {twin['seed_file']}")
        else:
            load_json(sf)

    # Verify LimeTorrents ships disabled by default in indexers twin seed
    idx_seed = load_json(REPO_ROOT / ".spec/twins/seeds/indexers.seed.json")
    idx_by_id = {i["id"]: i for i in idx_seed.get("default_indexers", [])}
    for req_enabled in ("idx-nzbgeek", "idx-tpb", "idx-yts"):
        if not idx_by_id.get(req_enabled, {}).get("enabled"):
            errors.append(f"Expected {req_enabled} enabled in default_indexers")
    if idx_by_id.get("idx-limetorrents", {}).get("enabled") is not False:
        errors.append("idx-limetorrents MUST ship disabled by default")

    conf_manifest = load_json(REPO_ROOT / ".spec/conformance/manifest.json")
    for vec_rel in conf_manifest.get("vectors", []):
        vf = REPO_ROOT / vec_rel
        if not vf.is_file():
            errors.append(f"Missing conformance vector file: {vec_rel}")
        else:
            load_json(vf)

    holdout = load_json(REPO_ROOT / ".spec/conformance/holdout_policy.json")
    if holdout.get("worker_visibility") != "FORBIDDEN":
        errors.append("holdout_policy.json must mark worker_visibility=FORBIDDEN")

    # Verify CLI contract exists and declares core commands
    cli_contract = load_json(REPO_ROOT / ".spec/contracts/cli.schema.json")
    if len(cli_contract.get("commands", [])) < 10:
        errors.append("cli.schema.json must declare all Yarrr CLI subcommands")

    # Verify golden legacy v0.2.1 SQLite migration fixture loads cleanly in WAL mode
    legacy_sql = REPO_ROOT / ".spec/conformance/fixtures/legacy_v021.sqlite.sql"
    if not legacy_sql.is_file():
        errors.append("Missing golden fixture .spec/conformance/fixtures/legacy_v021.sqlite.sql")
    else:
        with tempfile.TemporaryDirectory() as tmp:
            conn = sqlite3.connect(Path(tmp) / "legacy.sqlite")
            try:
                conn.executescript(legacy_sql.read_text(encoding="utf-8"))
                cnt = conn.execute("SELECT COUNT(*) FROM media_items").fetchone()[0]
                if cnt < 1:
                    errors.append("legacy_v021.sqlite.sql must seed at least 1 legacy media_item")
            finally:
                conn.close()

    # RULING-07: Enforce zero imports from application internal/ packages inside cmd/yarrr-twins/
    twins_dir = REPO_ROOT / "cmd/yarrr-twins"
    if twins_dir.is_dir():
        for gof in twins_dir.glob("*.go"):
            txt = gof.read_text(encoding="utf-8", errors="ignore")
            if "github.com/navanchauhan/yarrr/internal/" in txt:
                errors.append(f"RULING-07 violation: {gof.relative_to(REPO_ROOT)} imports internal/ package")

    # Secret-leak scan across .humans/ and .spec/
    for folder in (".humans", ".spec"):
        for path in (REPO_ROOT / folder).rglob("*"):
            if path.is_file():
                text = path.read_text(encoding="utf-8", errors="ignore")
                for pat in SECRET_PATTERNS:
                    if pat.search(text):
                        errors.append(f"Potential secret detected in {path.relative_to(REPO_ROOT)}")


def main():
    errors: list[str] = []
    pins = check_humans(errors)
    check_openapi(errors)
    check_mcp_and_schemas(errors)
    check_sqlite_ddl(errors)
    model_results = check_formal_models(errors)
    check_twins_conformance_policy(errors)

    summary = {
        "status": "PASS" if not errors else "FAIL",
        "humans_sha": pins["humans_sha"],
        "humans_bytes": pins["humans_bytes"],
        "spec_sha": pins["spec_sha"],
        "formal_models": model_results,
        "errors": errors,
    }
    print(json.dumps(summary, indent=2))
    if errors:
        sys.exit(1)


if __name__ == "__main__":
    main()
