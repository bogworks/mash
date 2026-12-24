---
status: accepted
date: 2026-12-24
decision-makers: the mash maintainers
---

# A push to a release line does not run ci.yml

Amends: ADR-0279

## Context and Problem Statement

[ADR 0279](0279-a-push-to-a-release-branch-runs-what-a-push-to-main-runs.md) made a push to a `release/**` branch run `ci.yml`, so
that a commit there had the checks the release check reads. A patch release line now has a merge queue of its own
([ADR 0280](0280-patch-release-lines-have-their-own-merge-queue-on-checks-the-released-tag-reports.md)): a change lands by a
fast-forward to the commit the queue tested. A trial on 24 December 2026 showed that the release check takes the queue run's own
`test (linux)` and `reproducible` on that commit. Does a push to a line need a run of its own?

## Decision Drivers

* The release check needs passed required checks on the commit it releases.
* A second run of the same commit adds 25 to 45 minutes.

## Considered Options

* A push to a release line does not run `ci.yml`.
* Keep the push trigger of ADR 0279.

## Decision Outcome

Chosen: "A push to a release line does not run `ci.yml`", because the queue's run already put the checks on the commit, and a second
run would only replace a green result. `policy-tests.yml` still runs on a push to these branches.

### Consequences

* Good, because a change to a line costs one full run less.
* Bad, because no run on the push supplies a required check that the queue did not wait for. So the merge conditions of the
  `release-lines` queue also require `full-tier`, which includes `test (linux, policy)`, on every line but `release/0.6`, whose
  `ci.yml` has no such job.
* Bad, because a required job that a line's `ci.yml` has and `full-tier` does not cover, or one that `release/0.6` gains, has to
  be added to those conditions.

### Confirmation

The workflow tests in `internal/release` pin that only a push to `main` triggers `ci.yml`, and `mergify_test.go` that only
`release/0.6` merges without `full-tier`.

## Pros and Cons of the Options

### A push to a release line does not run ci.yml

* Good, because the same commit is not tested twice.
* Bad, because the checks of a line's commit come from the queue's run alone.

### Keep the push trigger of ADR 0279

* Good, because every commit on a line gets every job of its workflow.
* Bad, because of the runner time above.

## More Information

The steps for a patch release line are in [docs/release.md](../release.md#patch-release-lines).
