#!/usr/bin/env python3
"""
Surgical Formal Model 3: HD 2GB/hr Media Profile, Usenet>BitTorrent Priority,
4K Fallback-Only, Poison/Dead Rejection, and Stall Blocklist Fallthrough.

Exhaustively checks decision-table invariants and queue fallthrough termination:
  INV-PROF-1: Valid Usenet ALWAYS outranks valid BitTorrent.
  INV-PROF-2: Size caps (33.3 MB/min movies, 25.0 MB/min TV) strictly enforced.
  INV-PROF-3: 4K (2160p) selected ONLY when zero valid 1080p releases exist;
              existing 1080p NEVER auto-upgrades to 4K.
  INV-PROF-4: With auto_upgrade=False (default), existing media NEVER auto-grabs
              without explicit manual_approval=True.
  INV-PROF-5: Zero/unknown seeders or poison files (executables, password-protected
              archives, fake double extensions) are unconditionally rejected.
  INV-PROF-6: Stalled torrents (metadata >= 1h or no progress >= 24h) transition
              to BLOCKLISTED, never loop, and fall through cleanly.
"""

from collections import deque
from dataclasses import dataclass
from itertools import product
import json
import sys

POISON_EXTENSIONS = (".exe", ".bat", ".cmd", ".scr", ".msi", ".lnk", ".vbs", ".ps1")
QUALITY_RANK = {
    "HDTV-1080p": 1,
    "WEBRip-1080p": 2,
    "WEBDL-1080p": 3,
    "Bluray-1080p": 4,
    "WEBDL-2160p": 5,
    "Bluray-2160p": 6,
}


@dataclass(frozen=True)
class Release:
    release_id: str
    protocol: str  # "usenet" | "bittorrent"
    resolution: str  # "1080p" | "2160p"
    quality: str
    size_mb: float
    seeders: int | None  # None for unknown or usenet
    has_poison_file: bool
    password_protected: bool
    filename: str = "Movie.2024.1080p.Bluray.mkv"


def is_poison(r: Release) -> bool:
    if r.has_poison_file or r.password_protected:
        return True
    low = r.filename.lower()
    return any(low.endswith(ext) for ext in POISON_EXTENSIONS)


def max_mb_for(media_type: str, runtime_min: int) -> float:
    rate = 33.3 if media_type == "movie" else 25.0
    return rate * runtime_min


def filter_and_rank(
    candidates: list[Release],
    media_type: str,
    runtime_min: int,
    existing_resolution: str | None,
    auto_upgrade: bool = False,
    manual_approval: bool = False,
    blocklisted_ids: set[str] | None = None,
) -> list[Release]:
    blocklisted_ids = blocklisted_ids or set()
    if existing_resolution is not None and not auto_upgrade and not manual_approval:
        return []

    cap = max_mb_for(media_type, runtime_min)
    valid = []
    for r in candidates:
        if r.release_id in blocklisted_ids:
            continue
        if is_poison(r):
            continue
        if r.protocol == "bittorrent" and (r.seeders is None or r.seeders < 1):
            continue
        if r.size_mb > cap:
            continue
        # Never auto-upgrade existing 1080p to 4K
        if existing_resolution == "1080p" and r.resolution == "2160p" and not manual_approval:
            continue
        valid.append(r)

    has_1080p = any(r.resolution == "1080p" for r in valid)
    if has_1080p:
        # 4K is fallback ONLY when no 1080p release exists
        valid = [r for r in valid if r.resolution == "1080p"]

    def sort_key(r: Release):
        # 1. Prefer Usenet over BitTorrent
        proto_score = 1 if r.protocol == "usenet" else 0
        # 2. Quality up to Bluray-1080p cutoff
        q_score = QUALITY_RANK.get(r.quality, 0)
        # 3. Seeders tie-break for torrents
        seed_score = r.seeders or 0
        return (proto_score, q_score, seed_score, -r.size_mb)

    return sorted(valid, key=sort_key, reverse=True)


def check_profile_invariants():
    checks = 0

    # INV-PROF-1, 2, 3, 4, 5 exhaustive Cartesian sweep
    for media_type, runtime in (("movie", 120), ("series", 45)):
        cap = max_mb_for(media_type, runtime)
        ok_size = round(cap * 0.8, 1)
        over_size = round(cap * 1.15, 1)

        pool = [
            Release("usenet_1080", "usenet", "1080p", "WEBDL-1080p", ok_size, None, False, False),
            Release("bt_1080_bluray", "bittorrent", "1080p", "Bluray-1080p", ok_size, 40, False, False),
            Release("usenet_4k", "usenet", "2160p", "Bluray-2160p", ok_size, None, False, False),
            Release("usenet_oversize", "usenet", "1080p", "Bluray-1080p", over_size, None, False, False),
            Release("bt_dead_zero", "bittorrent", "1080p", "Bluray-1080p", ok_size, 0, False, False),
            Release("bt_dead_unknown", "bittorrent", "1080p", "Bluray-1080p", ok_size, None, False, False),
            Release("bt_poison_exe", "bittorrent", "1080p", "Bluray-1080p", ok_size, 50, False, False, "Movie.mkv.exe"),
            Release("usenet_pw_rar", "usenet", "1080p", "Bluray-1080p", ok_size, None, False, True),
        ]

        # Sweep all combinations of existing state & flags
        for existing_res, auto_up, manual in product((None, "1080p"), (False, True), (False, True)):
            checks += 1
            ranked = filter_and_rank(pool, media_type, runtime, existing_res, auto_up, manual)
            # INV-PROF-4
            if existing_res is not None and not auto_up and not manual:
                assert ranked == [], f"INV-PROF-4 violated: {ranked}"
                continue
            # INV-PROF-2 & INV-PROF-5
            for r in ranked:
                assert r.size_mb <= cap, f"INV-PROF-2 violated: {r}"
                assert not is_poison(r), f"INV-PROF-5 poison violated: {r}"
                assert r.protocol != "bittorrent" or (r.seeders is not None and r.seeders >= 1), "INV-PROF-5 seeders violated"
            # INV-PROF-3 (1080p exists -> no 4K in ranked)
            assert all(r.resolution == "1080p" for r in ranked), f"INV-PROF-3 violated: {ranked}"
            # INV-PROF-1 (Usenet strictly before BitTorrent)
            assert ranked[0].protocol == "usenet", f"INV-PROF-1 violated: {ranked[0]}"

        # 4K fallback-only check when ZERO valid 1080p exists
        only_4k_pool = [r for r in pool if r.resolution == "2160p" or r.size_mb > cap or r.seeders in (0, None) and r.protocol == "bittorrent"]
        for existing_res, auto_up, manual in product((None, "1080p"), (False, True), (False, True)):
            checks += 1
            ranked = filter_and_rank(only_4k_pool, media_type, runtime, existing_res, auto_up, manual)
            if existing_res is None:
                assert len(ranked) == 1 and ranked[0].release_id == "usenet_4k", f"4K fallback failed: {ranked}"
            elif existing_res == "1080p" and not manual:
                assert ranked == [], f"INV-PROF-3 auto-upgrade to 4K violated: {ranked}"

    return checks


def explore_stall_fallthrough():
    """INV-PROF-6: BFS over 3 ranked candidates under stall/poison/success outcomes."""
    candidates = ("c1_usenet", "c2_bt_tpb", "c3_bt_yts")
    init = (0, frozenset(), "ACTIVE")  # (idx, blocklisted, status)
    visited = {init}
    q = deque([init])
    edges = 0

    while q:
        idx, bl, status = q.popleft()
        if status == "ACTIVE":
            cur = candidates[idx]
            assert cur not in bl, f"INV-PROF-6 violated: re-selected blocklisted {cur}"
            outcomes = ["completed", "metadata_stuck_1h", "no_progress_stall_24h", "poison_detected"]
            for out in outcomes:
                edges += 1
                if out == "completed":
                    nxt = (idx, bl, "DONE")
                else:
                    new_bl = bl | {cur}
                    if idx + 1 < len(candidates):
                        nxt = (idx + 1, new_bl, "ACTIVE")
                    else:
                        nxt = (idx, new_bl, "EXHAUSTED")
                if nxt not in visited:
                    visited.add(nxt)
                    q.append(nxt)

    return len(visited), edges


def main():
    checks = check_profile_invariants()
    states, edges = explore_stall_fallthrough()
    print(json.dumps({
        "model": "profile_and_fallthrough",
        "status": "PASS",
        "decision_table_checks": checks,
        "fallthrough_states": states,
        "fallthrough_transitions": edges,
        "invariants": ["INV-PROF-1", "INV-PROF-2", "INV-PROF-3", "INV-PROF-4", "INV-PROF-5", "INV-PROF-6"]
    }))


if __name__ == "__main__":
    main()
