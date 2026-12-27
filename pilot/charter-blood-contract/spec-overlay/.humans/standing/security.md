# Standing Mandate: Security (Language-Neutral)

## Objective
Maintain strict network isolation for BitTorrent/AirVPN, safe handling of untrusted downloaded files and metadata, secret hygiene, and timely dependency vulnerability remediation.

## Auto-Ship Envelope (0 Human Interruption)
- Patch/minor dependency and runtime CVE fixes shipped within 24 hours of detection when all tests and conformance gates pass.
- Hardening fixes for archive path traversal (zip-slip/rar-slip, including Windows backslash paths on POSIX), symlink escape, log secret redaction, input validation, and API auth enforcement.
- Zero expansion of network permissions, outbound hosts, or credential storage scope.
- Passes security probes, VPN leak-prevention checks, conformance suite, and external oracle holdouts.

## Escalation Boundaries (Emit 3-Option Decision Card)
- Major dependency upgrade that breaks public behavior or requires replacing a core protocol engine (BitTorrent, WireGuard, NNTP, or archive decoder).
- Any change to authentication model, encryption-at-rest scheme, or AirVPN kill-switch architecture.
- High/Critical vulnerability or unaudited cryptographic/TLS stack requiring compensating controls or prohibiting production cutover.
