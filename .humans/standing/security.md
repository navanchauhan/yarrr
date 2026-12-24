# Standing Mandate: Security

## Objective
Maintain strict network isolation for BitTorrent/AirVPN, safe handling of untrusted downloaded files and metadata, secret hygiene, and timely dependency vulnerability remediation.

## Auto-Ship Envelope (0 Human Interruption)
- Patch/minor Go module and runtime dependency CVE fixes shipped within 24 hours of detection when all tests and conformance gates pass.
- Hardening fixes for archive path traversal (zip-slip/rar-slip), symlink escape, log secret redaction, input validation, and API auth enforcement.
- Zero expansion of network permissions, outbound hosts, or credential storage scope.
- Passes security probes, VPN leak-prevention checks, conformance suite, and private holdouts.

## Escalation Boundaries (Emit 3-Option Decision Card)
- Major dependency upgrade that breaks public behavior or requires replacing a core library (e.g., BitTorrent, WireGuard, NNTP, or archive engine).
- Any change to authentication model, encryption-at-rest scheme, or AirVPN kill-switch architecture.
- High/Critical vulnerability with no upstream patch requiring a feature disable or compensating control.
