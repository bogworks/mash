---
status: accepted
date: 2026-12-29
decision-makers: Randy Bias (mash maintainer)
---

# From 0.7.1 the pre-tag gate requires a passing scale-test record

Amends: ADR-0001

## Context and Problem Statement

The scale test runs a candidate's binaries with many endpoints on several machines and writes a record of the run. Its
contract says the run is made on every release candidate, and that the release check refuses a candidate without a
passing record for that exact commit and those binaries. How does the gate take the record, and from which release?

## Decision Drivers

* A release must not be tagged on a run that did not happen, did not pass, or ran another commit or other bytes.
* The contract holds the first release cut after the run has passed once on a candidate, not 0.7.0.
* `publish` must stay one command.

## Considered Options

* Require the record from 0.7.1; below it, check it only when `--scale` is given.
* Require the record from 0.7.0.
* Require it from 0.7.1 and add a flag that lets a missed time limit through.

## Decision Outcome

Chosen option: require the record from 0.7.1. `release-check` and `release-check publish` take `--scale <file>`, and
`scaleFrom` in `scripts/releasecheck/scale.go` is the one constant. The record must be a PASS, of the candidate commit,
with the release profile, and name exactly `mash` and `mashctl` with the sha256 of the gate's own linux/amd64 builds.
Versions 0.7.0 and older are gated as before unless `--scale` is given.

The contract leaves a missed time limit to the maintainer. That needs no switch: the gate refuses, and no flag gets
round it.

### Consequences

* Good, because no release from 0.7.1 is tagged without a passing run of its own binaries.
* Bad, because such a release waits for the machines the run needs, and for a run that passes.

### Confirmation

`scripts/releasecheck/scale_test.go` runs each refusal and the version boundary.

## Pros and Cons of the Options

### Require the record from 0.7.0

* Good, because one release more is covered.
* Bad, because the run has not yet passed on any candidate.

### A flag for a missed time limit

* Good, because the maintainer's decision needs no code change.
* Bad, because a flag that passes a failed run can be used on any release without a record of why.

## More Information

* Amends ADR 0001 for the pre-tag gate's inputs only, as
  [ADR 0185](0185-from-0-6-0-the-pre-tag-gate-requires-the-upgrade-proof-receipts-and-publish-takes-them.md) did.
* Scale-test contract: REQ-004, REQ-005, DEC-002, DEC-003.
