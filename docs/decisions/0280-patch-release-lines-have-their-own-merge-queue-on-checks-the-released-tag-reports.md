---
status: accepted
date: 2026-12-23
decision-makers: the mash maintainers
---

# Patch release lines have their own merge queue, on checks the released tag reports

## Context and Problem Statement

A released line is patched on a branch `release/X.Y`, protected like `main`. Its pull requests run the workflows of that
branch, which start as those of the released tag. The default queue waits for `full-tier`
([ADR 0273](0273-the-full-linux-suite-does-not-run-on-a-pull-request-push.md)), which v0.6.5's `ci.yml` does not have.
How does the merge queue serve these branches?

## Decision Drivers

* A required check that no job reports waits for ever.
* `main`'s queue behaves as before.

## Considered Options

* A queue of its own for release lines, naming the checks the released tag reports.
* The default queue takes release lines too.

## Decision Outcome

Chosen: "A queue of its own for release lines", because the default queue's merge conditions cannot be met there.
It is entered on the default queue's conditions and merges on `pr-check`, `lint`, `changelog-notes`, `test (linux)` and
`reproducible`. The docs queue, the `hold` rule and the label rules take `main` and release lines alike.

### Consequences

* Good, because `main`'s conditions do not change.
* Bad, because a job a release line gains later, such as `test (linux, policy)`
  ([ADR 0270](0270-the-policy-tagged-tests-run-in-a-required-job-of-their-own.md)), is not waited for until it is added here.

### Confirmation

`internal/release/mergify_test.go` pins which queue each base takes, the queue's conditions and the rules.

## Pros and Cons of the Options

### A queue of its own for release lines

* Good, because each queue names checks that its branches report.
* Bad, because the entry conditions are written twice; a test compares them.

### The default queue takes release lines too

* Good, because there is no second copy.
* Bad, because it waits for `full-tier`, which a release line does not report.

## More Information

The settings of the branches are in [docs/branch-protection.md](../branch-protection.md).
