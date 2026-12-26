---
status: accepted
date: 2026-12-26
decision-makers: the mash maintainers
---

# A pull request loses no test without saying so

## Context and Problem Statement

Packages are about to be moved around to make the core a library. A test can be lost in such a move, or start to skip,
and every check stays green. Reading large diffs does not catch it reliably.

## Decision Drivers

* Moving code must not lose a test unnoticed.
* No new dependency, and no file that two pull requests both edit.

## Considered Options

* A. A check that lists the tests at the merge base and at the head, from the code, and compares them.
* B. A committed list of test names.
* C. Review only.

## Decision Outcome

Chosen option: A. `scripts/testlist` fails a pull request when a test is gone from its package and no new copy of its
name appears in another, when a test that existed now skips, itself or through a function or method of its package, or when the
build constraint of its file changed. A line `Tests-Removed: pkg.Name reason` in the pull request body accepts one test name in a
package, all its copies;
the check prints every accepted line. It runs on pull requests in the `adr-lint` workflow, built from the base commit, and
not on the merge queue's combined pull request, which has no body of its own.

### Consequences

* Good, because a lost or silenced test stops the pull request.
* Bad, because a removal that is meant needs a line in the body, one line per test name.
* Bad, because subtests, a changed skip condition, a skip through another package and a skip through a local alias of
  the testing value (`tb := t`) are not seen.

### Confirmation

* `scripts/testlist/main_test.go`.

## Pros and Cons of the Options

### B. A committed list of test names

* Good, because a removal shows in the diff.
* Bad, because every pull request that adds a test edits the same file, and they conflict.

### C. Review only

* Good, because there is nothing to build.
* Bad, because the moves are the diffs that are hardest to read.

## More Information

* [ADR 0223](0223-label-reset-and-adr-lint-run-on-pull-request-not-pull-request-target.md): how the workflow this check runs in is triggered.
