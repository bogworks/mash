---
status: accepted
date: 2026-12-29
decision-makers: the mash maintainers
---

# A push tests what it touches, the queue runs the suite in two halves, and the policy build is tested when policy code changes

Amends: ADR-0270

Amends: ADR-0273

Amends: ADR-0274

## Context and Problem Statement

In the last week of December a code change waited a median of 21 minutes for `test (changed)`, then about 11 minutes for
`test (linux)` in the merge queue. `test (changed)` failed in 16 of 201 runs. The queue itself failed in 7 of 132, and it is the
gate. `test (linux, policy)` took one of the two fast runners for about 10 minutes on every change, most of which touch no policy
code. How does a change reach `main` sooner, while a release is tested as fully as before?

## Decision Drivers

* A push answers in about five minutes.
* The full suite with the race detector still runs before a merge, every test of it once.
* A release candidate has passed everything, and a part that was skipped never reads as passed on it.
* Less machinery, not more.

## Considered Options

* Test the touched packages on a push, halve the suite in the queue, and test the policy build when policy code changes.
* Only halve the suite in the queue.
* More runners.

## Decision Outcome

Chosen: the first option, because each of the three waits has its own cause.

**A push** (amends [ADR 0274](0274-a-pull-request-push-tests-the-packages-the-change-can-affect.md) and, with it,
[ADR 0285](0285-the-tests-of-internal-endpoint-run-in-four-processes-too-and-so-do-both-on-a-push.md) and
[ADR 0291](0291-a-push-also-runs-a-named-list-of-whole-tree-tests.md)). `test (changed)` builds and vets the whole tree, so an
importer that no longer compiles still shows. Then `scripts/ci-test-changed` runs, without the race detector, the tests of the
packages the change touches and of those whose tests name a changed data file. In the five slow packages (`cmd/mashctl`,
`cmd/mash`, `internal/endpoint`, the package at the root and `scripts/releasecheck`) only the tests in the test files the change
touches run. The packages that import a changed one, and the named whole-tree tests, are left to the queue. No change asks for the
full suite on a push any more, `go.mod` and `.github/` included. The job uses the script of the checkout: it is no gate, and the
workflow file that calls it comes from the pull request as well.

**The queue** (amends [ADR 0273](0273-the-full-linux-suite-does-not-run-on-a-pull-request-push.md)). The untagged suite runs, with
the race detector, as two jobs, `test (linux, part 1 of 2)` and `test (linux, part 2 of 2)`, one on each `mash-queue-test` runner. `scripts/ci-test-parts -shard i/n`
divides it: both halves work out the whole division, check that every test of a split package is in exactly one part, and run their
own share. `cmd/mash` is split as `cmd/mashctl` and `internal/endpoint` are. The check `test (linux)` keeps its name and passes only
when both halves passed, so nothing that reads it changes.

**The policy build** (amends [ADR 0270](0270-the-policy-tagged-tests-run-in-a-required-job-of-their-own.md)). `test (linux, policy)`
runs in the queue and on `main` when policy code changed; `scripts/ci-changes` says what that is, and any doubt means it runs. The
nightly run on `main` always includes it.

**A release candidate always has its own policy run.** The job also runs whenever the version in
`plugin/.claude-plugin/plugin.json` has no tag yet. A release preparation sets that version, so every queue run from the
preparation to the tag includes the policy build, a fix that comes after the preparation too. So does every run on a release line.
`release.RequiredChecks` still names `test (linux, policy)`, and a skipped run does not satisfy it: a candidate without a passed one
is refused.

### Consequences

* Good, because a push and the queue answer sooner, and the policy job no longer holds a runner on most changes.
* Good, because the push job loses its fallback, its list of tests to skip and its list of whole-tree tests.
* Bad, because more failures show first in the queue: those in the packages that import the changed one, data races, and most tests
  of the five slow packages.
* Bad, because a change to other code can break the policy build and merge. The nightly run finds it, up to a day later.
* Bad, because a change to policy code has three jobs for the two test runners, so it waits longer than others.

### Confirmation

`internal/release` runs the scripts of `test (linux)`, `full-tier` and `pr-check` with every result of the jobs they read, pins the
two halves, and holds each file with a `policy` build constraint to be policy code. Its tests of the release check refuse a
candidate whose `test (linux, policy)` was skipped. The tests of `scripts/ci-test-parts` hold the two halves together to the whole
suite, and those of `scripts/ci-test-changed` cover each branch of the rule.

## Pros and Cons of the Options

### Test the touched packages on a push, halve the suite in the queue, and test the policy build when policy code changes

* Good, because it shortens every step a change waits for.
* Bad, because the queue finds more of the failures.

### Only halve the suite in the queue

* Good, because a push finds as much as before.
* Bad, because the longest wait, the one on the push, stays.

### More runners

* Good, because no test moves.
* Bad, because one process running tests one after another is no faster with more runners, and there is no machine to spare.

## More Information

The table of jobs by event is [docs/ci-table.md](../ci-table.md). The runners are those of
[ADR 0278](0278-the-queue-s-two-linux-test-jobs-run-on-runners-of-their-own.md): the two halves and the policy job carry the label.
