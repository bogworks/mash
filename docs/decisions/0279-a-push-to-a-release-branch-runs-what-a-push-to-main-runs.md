---
status: accepted
date: 2026-12-23
decision-makers: the mash maintainers
---

# A push to a release branch runs what a push to main runs

Amends: ADR-0273

## Context and Problem Statement

[ADR 0273](0273-the-full-linux-suite-does-not-run-on-a-pull-request-push.md) runs the full Linux jobs on a merge-queue draft
and on `main` only. A released line is patched on a `release/**` branch. The release gate reads the checks of the commits it releases,
and `ci.yml` did not run on a push to such a branch. Which checks does a commit there get?

## Decision Drivers

* The release gate needs the same checks on a commit of a release branch as on one of `main`.
* `policy-tests.yml` already runs on a push to these branches.

## Considered Options

* A push to a `release/**` branch runs what a push to `main` runs.
* Leave `ci.yml` on pushes to `main` only.

## Decision Outcome

Chosen: "A push to a `release/**` branch runs what a push to `main` runs", because the release gate needs the same checks on that
branch's commits. It applies to a branch that patches a released line, and to nothing else. An ordinary pull request push runs what
ADR 0273 says.

### Consequences

* Good, because a commit on a release branch carries the checks the release gate looks for.
* Bad, because each push to such a branch costs the full suite.

### Confirmation

The workflow tests in `internal/release` pin the push trigger of `ci.yml`.

## Pros and Cons of the Options

### A push to a release branch runs what a push to main runs

* Good, because it is one entry in the trigger.
* Bad, because of the job minutes above.

### Leave ci.yml on pushes to main only

* Good, because nothing changes.
* Bad, because a patch release would have no `ci.yml` checks on its commit.

## More Information

The table of jobs by event is [docs/ci-table.md](../ci-table.md).
