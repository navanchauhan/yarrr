#!/usr/bin/env python3
"""
Surgical Formal Model 1: AirVPN Fail-Closed Kill-Switch & Usenet Routing
Explores 100% of reachable states via BFS and proves:
  INV-VPN-1: When airvpn_enabled=True, ZERO BitTorrent traffic (peer, tracker,
             dht, pex, lsd, torrent_dns) ever traverses HOST_IFACE.
  INV-VPN-2: When airvpn_enabled=True and tunnel != UP, all BitTorrent sends
             are BLOCKED_FAIL_CLOSED and active torrents are PAUSED_VPN_DOWN.
  INV-VPN-3: When route_usenet_via_vpn=False (default), Usenet direct TLS (:563)
             operates over HOST_TLS_DIRECT regardless of AirVPN state; when True,
             Usenet obeys the identical fail-closed AirVPN gate.
  INV-VPN-4: During AirVPN API best-server rotation (ROTATING), BitTorrent is
             halted BEFORE endpoint swap and only resumes once TUNNEL_UP.
"""

from collections import deque
from dataclasses import dataclass
import json
import sys

BT_TRAFFIC_CLASSES = ("peer", "tracker", "dht", "pex", "lsd", "torrent_dns")


@dataclass(frozen=True)
class State:
    airvpn_enabled: bool
    tunnel: str  # DISABLED, DISCONNECTED, CONNECTING, UP, ROTATING
    route_usenet_via_vpn: bool
    forwarded_port: int  # 0 (none) or 41234 (assigned)
    bt_jobs_state: str  # IDLE, RUNNING, PAUSED_VPN_DOWN


def route_packet(s: State, traffic_class: str, buggy_fallback: bool = False) -> str:
    if traffic_class in BT_TRAFFIC_CLASSES:
        if not s.airvpn_enabled:
            return "HOST_IFACE"
        if s.tunnel == "UP":
            return "AIRVPN_WG_IFACE"
        if buggy_fallback:
            return "HOST_IFACE"
        return "BLOCKED_FAIL_CLOSED"
    if traffic_class == "usenet_tls_563":
        if not s.route_usenet_via_vpn:
            return "HOST_TLS_DIRECT"
        if not s.airvpn_enabled:
            return "BLOCKED_FAIL_CLOSED"
        if s.tunnel == "UP":
            return "AIRVPN_WG_IFACE"
        return "BLOCKED_FAIL_CLOSED"
    raise ValueError(f"unknown traffic class: {traffic_class}")


def transitions(s: State):
    out = []
    # Toggle AirVPN
    if not s.airvpn_enabled:
        out.append(("enable_airvpn", State(True, "DISCONNECTED", s.route_usenet_via_vpn, 0,
                                           "PAUSED_VPN_DOWN" if s.bt_jobs_state == "RUNNING" else s.bt_jobs_state)))
    else:
        # Disabling AirVPN explicitly pauses running jobs or leaves idle
        out.append(("disable_airvpn", State(False, "DISABLED", s.route_usenet_via_vpn, 0,
                                            "IDLE" if s.bt_jobs_state == "PAUSED_VPN_DOWN" else s.bt_jobs_state)))

    # Toggle optional route_usenet_via_vpn
    out.append(("toggle_usenet_vpn", State(s.airvpn_enabled, s.tunnel, not s.route_usenet_via_vpn,
                                           s.forwarded_port, s.bt_jobs_state)))

    # Tunnel lifecycle when AirVPN enabled
    if s.airvpn_enabled:
        if s.tunnel == "DISCONNECTED":
            out.append(("wg_connect_start", State(True, "CONNECTING", s.route_usenet_via_vpn, 0,
                                                  "PAUSED_VPN_DOWN" if s.bt_jobs_state != "IDLE" else "IDLE")))
        elif s.tunnel == "CONNECTING":
            out.append(("wg_handshake_ok", State(True, "UP", s.route_usenet_via_vpn, 41234, s.bt_jobs_state)))
            out.append(("wg_handshake_fail", State(True, "DISCONNECTED", s.route_usenet_via_vpn, 0,
                                                   "PAUSED_VPN_DOWN" if s.bt_jobs_state != "IDLE" else "IDLE")))
        elif s.tunnel == "UP":
            out.append(("wg_drop", State(True, "DISCONNECTED", s.route_usenet_via_vpn, 0,
                                         "PAUSED_VPN_DOWN" if s.bt_jobs_state == "RUNNING" else s.bt_jobs_state)))
            out.append(("api_select_best_server_start", State(True, "ROTATING", s.route_usenet_via_vpn, 0,
                                                              "PAUSED_VPN_DOWN" if s.bt_jobs_state == "RUNNING" else s.bt_jobs_state)))
            if s.bt_jobs_state in ("IDLE", "PAUSED_VPN_DOWN"):
                out.append(("bt_start_or_resume", State(True, "UP", s.route_usenet_via_vpn, s.forwarded_port, "RUNNING")))
        elif s.tunnel == "ROTATING":
            out.append(("api_select_best_server_ok", State(True, "UP", s.route_usenet_via_vpn, 41234, s.bt_jobs_state)))
            out.append(("api_select_best_server_fail", State(True, "DISCONNECTED", s.route_usenet_via_vpn, 0,
                                                             "PAUSED_VPN_DOWN" if s.bt_jobs_state != "IDLE" else "IDLE")))
    else:
        if s.bt_jobs_state == "IDLE":
            out.append(("bt_start_no_vpn", State(False, "DISABLED", s.route_usenet_via_vpn, 0, "RUNNING")))
        elif s.bt_jobs_state == "RUNNING":
            out.append(("bt_stop", State(False, "DISABLED", s.route_usenet_via_vpn, 0, "IDLE")))

    if s.bt_jobs_state == "RUNNING":
        out.append(("bt_stop", State(s.airvpn_enabled, s.tunnel, s.route_usenet_via_vpn, s.forwarded_port, "IDLE")))

    return out


def check_invariants(s: State, buggy_fallback: bool = False):
    # INV-VPN-1 & INV-VPN-2
    for tc in BT_TRAFFIC_CLASSES:
        decision = route_packet(s, tc, buggy_fallback=buggy_fallback)
        if s.airvpn_enabled:
            if decision == "HOST_IFACE":
                return f"INV-VPN-1 violated: {tc} leaked to HOST_IFACE in state {s}"
            if s.tunnel != "UP" and decision != "BLOCKED_FAIL_CLOSED":
                return f"INV-VPN-2 violated: {tc} got {decision} while tunnel={s.tunnel}"
            if s.tunnel == "UP" and decision != "AIRVPN_WG_IFACE":
                return f"INV-VPN-2 violated: {tc} not routed via AIRVPN_WG_IFACE when tunnel=UP"
    if s.airvpn_enabled and s.tunnel != "UP" and s.bt_jobs_state == "RUNNING":
        return f"INV-VPN-2/4 violated: bt_jobs_state=RUNNING while tunnel={s.tunnel}"

    # INV-VPN-3
    usenet_decision = route_packet(s, "usenet_tls_563", buggy_fallback=buggy_fallback)
    if not s.route_usenet_via_vpn:
        if usenet_decision != "HOST_TLS_DIRECT":
            return f"INV-VPN-3 violated: default Usenet got {usenet_decision}"
    else:
        expected = "AIRVPN_WG_IFACE" if (s.airvpn_enabled and s.tunnel == "UP") else "BLOCKED_FAIL_CLOSED"
        if usenet_decision != expected:
            return f"INV-VPN-3 violated: VPN-routed Usenet got {usenet_decision}, expected {expected}"

    return None


def explore(buggy_fallback: bool = False):
    init = State(airvpn_enabled=True, tunnel="DISCONNECTED", route_usenet_via_vpn=False,
                 forwarded_port=0, bt_jobs_state="IDLE")
    visited = {init}
    queue = deque([(init, [])])
    transitions_checked = 0

    while queue:
        state, trace = queue.popleft()
        err = check_invariants(state, buggy_fallback=buggy_fallback)
        if err:
            return False, len(visited), transitions_checked, err, trace
        for action, nxt in transitions(state):
            transitions_checked += 1
            if nxt not in visited:
                visited.add(nxt)
                queue.append((nxt, trace + [action]))

    return True, len(visited), transitions_checked, None, []


def main():
    ok, states, edges, err, trace = explore(buggy_fallback=False)
    if not ok:
        print(json.dumps({"model": "airvpn_killswitch", "status": "FAIL", "error": err, "trace": trace}))
        sys.exit(1)

    # Negative mutation self-check: ensure the model catches a host-fallback bug!
    mut_ok, _, _, mut_err, _ = explore(buggy_fallback=True)
    if mut_ok:
        print(json.dumps({"model": "airvpn_killswitch", "status": "FAIL",
                          "error": "Mutation self-check failed to catch HOST_IFACE leak"}))
        sys.exit(1)

    print(json.dumps({
        "model": "airvpn_killswitch",
        "status": "PASS",
        "reachable_states": states,
        "transitions_checked": edges,
        "invariants": ["INV-VPN-1", "INV-VPN-2", "INV-VPN-3", "INV-VPN-4"],
        "mutation_self_check": f"caught ({mut_err.split(':')[0]})"
    }))


if __name__ == "__main__":
    main()
