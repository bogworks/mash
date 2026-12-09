---
status: accepted
date: 2026-12-09
decision-makers: mash maintainer, through contract mash-mail-mode r3 and the mash lead (mail #846)
---

# mash-mail is a third release program and is not held to upgrade receipts

Amends: ADR-0237

## Context and Problem Statement

[ADR 0237](0237-mash-mail-is-a-separate-diagnostic-program-on-the-endpoint-library.md) adds `mash-mail`, and the lead
wants it in the 0.6.4 downloads. A release carried eight binaries (`mash` and `mashctl` for four targets). How does
`mash-mail` ship, and is it held to the upgrade proof that compares each binary with the previous release's?

## Decision Drivers

* The release gate checks the exact asset set, the SHA256SUMS names and the SBOMs; a new binary must be in all of them.
* No earlier release has `mash-mail`, so an upgrade comparison for it has nothing to compare with.

## Considered Options

* A third release program, built, attested and listed like `mashctl`, held to upgrade receipts from the next release on
  (not now).
* A third release program, not held to upgrade receipts (chosen).
* Not shipped in the release; built by `go install` only.

## Decision Outcome

Chosen option: the second. A release carries twelve binaries and twelve SBOMs, plus the two scripts and SHA256SUMS.
`release.Programs` lists the three; `release.UpgradePrograms` (`mash`, `mashctl`) lists those compared with the previous
release. `install.sh` still installs only `mash` and `mashctl`. The workflow's bare `mash-*` download patterns would have
matched `mash-mail-*`, so they are `mash-[dl]*`.

### Consequences

* Good, because `mash-mail` is downloadable beside the others, built twice and attested.
* Neutral, because adding it to `UpgradePrograms` later is one line, once a release has it.
* Bad, because re-verifying an already published release now asks for twelve binaries, as when `mashctl` joined.

### Confirmation

`TestPrograms_includeMashMail`, `TestRelease_mashMailIsBuiltAndCarriedThroughEveryJob` and the sums case for
`mash-mail-linux-amd64` in the release and release-check tests.

## Pros and Cons of the Options

### Third program, not held to upgrade receipts

* Good, because the upgrade proof does not fail on a binary with no predecessor.
* Bad, because a regression of `mash-mail` across upgrades is not proven.

### Held to upgrade receipts now

* Bad, because every receipt and the upgrade proof would fail: no previous release carries it.

### Not shipped

* Bad, because a person without Go cannot get it.

## More Information

Contract `contracts/interactive-mail-mode.md`; PR #2450 (the program) and #2462 (this packaging).
