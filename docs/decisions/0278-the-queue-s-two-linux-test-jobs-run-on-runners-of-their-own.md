---
status: accepted
date: 2026-12-23
decision-makers: the mash maintainers
---

# The queue's two Linux test jobs run on runners of their own

Amends: ADR-0222

## Context and Problem Statement

[ADR 0222](0222-queue-jobs-run-on-the-mash-queue-runners.md) sends every job a merge requires to the `mash-queue` runners when it
runs on a merge-queue draft, and it counts two of them. [ADR 0270](0270-the-policy-tagged-tests-run-in-a-required-job-of-their-own.md)
made the heavy jobs three: `test (linux)`, `test (linux, policy)` and `reproducible`, so one of them waits. While the two test jobs
hold both runners, the short jobs of the draft wait as well. The runners also differ in speed: on 23 December `test (linux)` took
10.6 minutes on one and 34.4 minutes on another, with the same 73 packages and none cached, and GitHub cannot be told to prefer a
runner. How do the long test jobs get the runners that suit them, without holding the ones the rest of the draft needs?

## Decision Drivers

* A job of seconds should not wait for a test job of many minutes.
* The tests of a draft should run on the fast runners.
* Every job stays on a self-hosted runner picked by a literal label, with no fallback ([ADR 0079](0079-ci-and-release-jobs-run-on-self-hosted-runners-only.md)).
* Which runners take the tests should be a matter of labels, not of workflow edits.

## Considered Options

* A label of their own for the two test jobs.
* More runners labelled `mash-queue`.

## Decision Outcome

Chosen: "A label of their own for the two test jobs". On a merge-queue draft `test` and `test-policy` of `ci.yml` run on
`[self-hosted, mash-queue-test]`. Their `runs-on` is the form of ADR 0222 with that one label changed: the same three conditions, and
`[self-hosted, rh-linux]` everywhere else, as before.

This replaces what ADR 0222 says of the runner of `test`, and ADR 0270 of `test-policy`. Every other job on a draft keeps the
runner it has.

**No runner means queued.** If no runner carries `mash-queue-test`, both tests wait until one gets the label. They do not move to
`mash-queue` or any other runner.

### Consequences

* Good, because the short required jobs and `reproducible` no longer wait for the two test jobs.
* Good, because a machine takes or leaves the tests by its label alone.
* Bad, because there is one more label to keep on a runner. With none, no code change merges.
* Neutral, because a runner may carry both labels. It then takes either kind of job, and the two kinds can wait for each other on it.

### Confirmation

In `internal/release`: `TestQueueTestRunners_onlyTheTwoLinuxTestJobs` reads every workflow and finds the label in the `runs-on` of these
two jobs and nowhere else, `TestCITable_namesTheQueueTestRunners` holds `docs/ci-table.md` to it, and
`TestActionlintConfig_declaresEveryCustomLabel` requires the label in `.github/actionlint.yaml`.

## Pros and Cons of the Options

### A label of their own for the two test jobs

* Good, because it changes one word in each of two jobs.
* Bad, because a runner for the tests stands idle while no draft is tested.

### More runners labelled `mash-queue`

* Good, because the workflows do not change.
* Bad, because any job takes any of them, so with enough waiting jobs the tests hold them all again.

## More Information

The table of jobs by event is [docs/ci-table.md](../ci-table.md).
