---
status: accepted
date: 2026-12-28
decision-makers: the mash maintainers
---

# The nightly job may be dispatched on a release branch

Amends: ADR-0160

## Context and Problem Statement

[ADR 0160](0160-macos-runs-on-tagged-releases-only-and-the-ephemeral-pilot-runs-nightly.md) put the ephemeral-runner
pilot, `test (linux, eph)`, on a schedule on main only, and the job's `if` allows no other ref. A release branch (a fix on
top of a released or candidate commit) needs a green nightly before its tag. A `workflow_dispatch` of `nightly.yml` on
such a branch skips the job.

## Decision Drivers

* A release branch gets a green nightly on its own commit before its tag.
* The eph leg still never runs per change.

## Considered Options

* A. Let the job also run on `refs/heads/release/*`, with the triggers unchanged.
* B. Keep the job on main only.

## Decision Outcome

Chosen option: A.

* The job's `if` allows `refs/heads/main` and `refs/heads/release/*`.
* The triggers stay `schedule` and `workflow_dispatch`. The schedule still runs on main only, because GitHub runs
  schedules on the default branch. On a release branch the job runs only when somebody dispatches it.
* The job stays advisory to the merge queue and `release.RequiredChecks`, as ADR 0160 has it.

### Consequences

* Good, because a release branch can have a nightly run on the commit that is to be tagged.
* Bad, because no workflow condition or release check holds the tag for that run: whoever tags has to dispatch it and read
  the result.
* Bad, because a dispatch uses the workflow file of the branch: a release branch cut from a commit without this change has
  to carry it.

### Confirmation

`TestCITable_matchesTheWorkflows` in `internal/release` matches the job's `if` whole and fails on any other condition.

## Pros and Cons of the Options

### B. Keep the job on main only

* Good, because it changes nothing.
* Bad, because a release branch cannot get the run it needs before its tag.

## More Information

Amends [ADR 0160](0160-macos-runs-on-tagged-releases-only-and-the-ephemeral-pilot-runs-nightly.md).
