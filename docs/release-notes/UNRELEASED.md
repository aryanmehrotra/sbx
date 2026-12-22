# Unreleased

Changes merged since the last release, collected one line per pull request. At release time
they are folded into `vX.Y.Z.md` from TEMPLATE.md, and this file is reset to empty sections.
This file is never a release body itself.

How to add a line:

- Write for a user, not a reviewer: what they can now do, or the symptom that is fixed.
- One line, about 20 words, starting with the command, flag or field in code font when there is one.
- Put it under exactly one section. A behaviour change that needs action from a user is Breaking.
- No links, or absolute ones only: relative links break once this text becomes a release body.
- Internal changes (tests, CI, refactors, contributor and style docs) do not get a line. A new
  user guide does.
- A pull request that changes `main.go` or `internal/` either adds a line here or ticks "No:
  internal only" in the PR template; CI checks it (`scripts/check-unreleased.sh`).

Shapes: "`sbx COMMAND --FLAG` now does WHAT THE USER GETS." or "SYMPTOM no longer happens when CONDITION."

At release time, Breaking and Changed become the note's "Before you upgrade", Added becomes
"Highlights", and Fixed becomes "Fixes".

## Breaking

- `sbx serve` on native docker now closes the host to a filtered sandbox and refuses private ranges in its filter; open a range with `--vm-egress-allow`.
- `--vm-egress-allow` no longer opens `10.231.0.0/16` or `198.18.0.0/15` to a filtered sandbox.

## Added

## Changed

## Fixed

- Code contexts no longer fail with `403` on `opensandbox/code-interpreter` v1.2.0, which makes its own Jupyter token.
- Egress deny CIDRs now also block the same IPv4 address written as NAT64 or 6to4.
