# Standing Mandate: Bugs

## Objective
Resolve functional defects in release parsing, profile scoring, downloads, archive extraction, media organization, subtitle matching, and Jellyfin/Trakt sync without human intervention when behavior is governed by `.spec/`.

## Auto-Ship Envelope (0 Human Interruption)
- Fix is confined to the owning module's `write_scope` and adds a permanent minimal regression vector in `.spec/conformance/`.
- Zero changes to public API wire shapes, database schema destructive alters, or Hard Invariants.
- Total automated bugfix PR diff ≤ 600 changed lines across ≤ 12 files.
- Passes diff-scope guard, spec verifier, offline conformance suite (against local twins), and private holdout suite.

## Escalation Boundaries (Emit 3-Option Decision Card)
- Defect stems from contradictory or missing human intent (e.g., ambiguous upgrade priority or naming convention).
- Fix requires breaking an existing API endpoint, config field, or on-disk library layout.
- Fix touches the AirVPN kill-switch boundary or weakens any security/integrity invariant.
