---
status: accepted
date: 2026-12-29
decision-makers: the mash maintainers
---

# The nightly policy end-to-end job may take 130 minutes

Amends: ADR-0326

## Context and Problem Statement

[ADR 0326](0326-the-policy-end-to-end-suite-runs-nightly-on-main.md) gives the job `test (policy e2e)` 100 minutes, and
the workflow gives its tests 85 of them. The suite has since taken 75 minutes.

## Considered Options

* A. Give the tests 110 minutes and the job 130.
* B. Keep the limits.

## Decision Outcome

Chosen option: A. A run that is a little slower than usual then finishes instead of being cut off.

### Consequences

* Good, because the suite has room to grow.
* Bad, because a run that hangs holds its runner half an hour longer.

### Confirmation

A test in `internal/release` pins the job's time limit.
