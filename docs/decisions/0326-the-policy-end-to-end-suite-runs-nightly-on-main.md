---
status: accepted
date: 2026-12-28
decision-makers: the mash maintainers
---

# The policy end-to-end suite runs nightly on main

Amends: ADR-0123

## Context and Problem Statement

The end-to-end suite of the policy, `scripts/policye2e`, is behind the build tag `e2e`. No check built it or ran it, so
it stopped compiling and two of its tests fell behind the product without anybody seeing it. A full run takes about an
hour, too long for a check on every change. [ADR 0123](0123-an-advisory-shadow-test-job-runs-on-ephemeral-runners-under-a-fourth-label-list.md)
put one job only on the ephemeral runners.

## Decision Drivers

* A change that stops the suite compiling fails on that change.
* The suite runs often enough that a stale test is seen within a day.
* It starts servers and processes, so it runs where nothing is left for the next job.

## Considered Options

* A. Vet it on every change and run it nightly on `main`, on an ephemeral runner.
* B. Run it on every change.
* C. Vet it only, and keep running it by hand.

## Decision Outcome

Chosen option: A.

* `lint.yml` runs `go vet -tags e2e ./scripts/policye2e`.
* `nightly.yml` has a second job, `test (policy e2e)`, on `[self-hosted, rh-linux-eph]`, that runs
  `scripts/policye2e/run.sh all` directly, with no container of its own.
* It needs `test (linux, eph)` and runs also when that job failed. It runs on `main` only, never on a `release/*` branch.
* It may take 130 minutes, more than any other job.
* The upgrade test starts from the published v0.6.6 binaries, checked against checksums written in the workflow.
* It is advisory: it is not in `pr-check`, `release.RequiredChecks` or `.mergify.yml`.

### Consequences

* Good, because a suite that no longer compiles fails its pull request.
* Good, because a stale or failing end-to-end test shows within a day.
* Bad, because a change that breaks the suite's behaviour still merges; the nightly run finds it afterwards.
* Bad, because a newer starting release needs a change to the workflow's version and checksums and to `run.sh`.

### Confirmation

The tests in `internal/release` pin the runner labels, the time limit, the job's `if` and its row in `docs/ci-table.md`.

## Pros and Cons of the Options

### B. Run it on every change

* Good, because a break would not merge.
* Bad, because it adds about an hour to every change.

### C. Vet it only

* Good, because it costs seconds.
* Bad, because tests that no longer match the product would stay unseen.

## More Information

Amends [ADR 0123](0123-an-advisory-shadow-test-job-runs-on-ephemeral-runners-under-a-fourth-label-list.md).
