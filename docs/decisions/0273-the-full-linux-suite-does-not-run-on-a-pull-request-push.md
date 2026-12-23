---
status: accepted
date: 2026-12-23
decision-makers: the mash maintainers
---

# The full Linux suite does not run on an ordinary pull request push

## Context and Problem Statement

`test (linux)` and `test (linux, policy)` ran on every pull request push and again on the merge queue's draft. The full suite took about three quarters of the job minutes a change cost. The queue tests the exact commit `main` moves to, and the release gate reads the checks of commits on `main`, so the run on a push decides nothing that the queue's run does not decide again.

## Decision Drivers

* The job minutes per change, and the wait for a runner that follows from them.
* The queue's full run stays the gate, and the release gate finds the same check names on the same commits.
* A change to as few lines of the workflow as possible.

## Considered Options

* Run the two test jobs on a queue draft and on `main` only.
* Keep them on every push.
* Test on a push only what the change touches.

## Decision Outcome

Chosen: "Run the two test jobs on a queue draft and on `main` only", because it removes the larger cost now with the condition `reproducible` already has. `pr-check` accepts the skip on an ordinary pull request push exactly as it does for `reproducible`.

Mergify can merge a pull request that is already on top of `main` from the front of an idle queue on the checks of its push, with no draft. So a job `full-tier`, which runs on a queue draft only and passes only when the three jobs succeeded there or the change is docs-only, is a merge condition of the default queue. A job that was skipped is not a success, so the checks of a push cannot satisfy it.

The pull request that adds `full-tier` is not held by it, because Mergify reads its conditions from `main`; a draft made after it merges is `main` with the queued pull requests, so it has the job.

Testing what the change touches on a push is wanted too, as a job of its own with a name of its own. It is a later decision.

### Consequences

* Good, because a change costs about 67 job minutes instead of about 111 (estimated from the measured times of the jobs).
* Bad, because no test runs on a pull request push. Until a push job for the changed packages lands, a push is checked by `conformance` (build, `go vet`, `gofmt`, module files) and by the tests the author runs locally. A failing test or a data race then shows first in the queue, which costs a queue run and a second try, and can delay the other pull requests of its batch.
* Bad, because the automated review and the entry to the queue, which follow `pr-check`, no longer wait for the tests.

### Confirmation

`internal/release` pins the condition of the three heavy jobs and runs `pr-check`'s script with each of them skipped on a push, a queue draft and a push to `main`, runs `full-tier`'s script, and requires it in the queue's merge conditions and not in its entry conditions. `docs/ci-table.md` and its test list the events of each job.

## Pros and Cons of the Options

### Run the two test jobs on a queue draft and on main only

* Good, because it is a few lines and the gate is unchanged.
* Bad, because the author learns of a test failure later.

### Keep them on every push

* Good, because a failure shows before the queue.
* Bad, because the suite runs twice for almost every change.

### Test on a push only what the change touches

* Good, because most failures would still show before the queue.
* Bad, because it needs a selection rule and takes longer to build.

## More Information

Extends the rule `reproducible` already follows. The two jobs are those of [ADR 0270](0270-the-policy-tagged-tests-run-in-a-required-job-of-their-own.md).
