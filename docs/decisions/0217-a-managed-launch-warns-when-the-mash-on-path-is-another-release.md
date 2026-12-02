---
status: accepted
date: 2026-12-02
decision-makers: Randy Bias (mash maintainer)
---

# A managed launch warns when the mash on PATH is another release

Amends: ADR-0191

## Context and Problem Statement

[ADR 0191](0191-a-pinned-plugin-rechecks-its-cached-mash-once-per-session-and-doctor-shows-which-mash-runs.md) gives
the `launcher` row of `mash doctor` two outcomes: ok for the pinned copy (or `MASH_BIN`) and a warning when the launcher
fell back to the `PATH`. The code since #1535 also warns on a managed launch when a `mash` on the `PATH` is a different
release from the pinned one, and the 0.6.2 notes say so. No decision records it (issue #2088). What does the row say
on a managed launch?

## Decision Drivers

* A person who types `mash` in a shell may run a different release from the one the plugin runs.
* The row must stay cheap and must never fail doctor.
* Nothing should be said when there is no other `mash` or it is the same release.

## Considered Options

* Managed launch is always ok (ADR 0191 as written).
* Managed launch is ok, and a warning when the `mash` on the `PATH` is another release (chosen).

## Decision Outcome

Chosen: when `MASH_LAUNCHED_FROM` is `managed`, the `launcher` row is ok (`pinned mash <version>`) unless a `mash`
on the `PATH` reports a different release, and then it is a warning: `pinned mash 0.6.1; mash on PATH is 0.6.0`. A
`PATH` mash that is absent, the same release, or cannot report its version leaves the row ok. The `path` and `override`
values behave as ADR 0191 says. The check runs only in `mash doctor`, never in hook mode.

### Consequences

* Good, because a stale `mash` on the `PATH` is visible where a person looks for it.
* Neutral, because it is a warning, so doctor still ends with no problem.

### Confirmation

`cmd/mash/launchercheck_test.go` (the "differs" case) and the `launcher` row in
[mash doctor](../reference/mash-doctor.md).

## Pros and Cons of the Options

### Always ok on a managed launch

* Good, because it is simplest.
* Bad, because a stale `PATH` mash goes unseen.

### Warn when the PATH mash is another release

* Good, because it shows the mismatch with no new setting.
* Bad, because it runs `mash --version` once on the `PATH` copy.

## More Information

Issue #2088; PR #1535; [ADR 0191](0191-a-pinned-plugin-rechecks-its-cached-mash-once-per-session-and-doctor-shows-which-mash-runs.md).
