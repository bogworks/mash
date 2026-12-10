---
status: accepted
date: 2026-12-10
decision-makers: Randy Bias (mash maintainer)
---

# CodeQL runs on push to main, in the merge queue and weekly, not on pull request heads

Amends: ADR-0079

## Context and Problem Statement

[ADR 0079](0079-ci-and-release-jobs-run-on-self-hosted-runners-only.md) keeps `codeql` in the required check set and
runs every job on self-hosted runners. CodeQL ran on every pull request head. On 7 to 10 December it took about 3,650
runner-minutes in three days: 281 pull-request-head runs, 47 push runs and 99 cancelled runs (1,898 minutes), 47 of them
stopped at the 30-minute timeout, all on the `dev1` and `dev2` runners. The runs queued ahead of the checks that block a
merge. How does mash keep code scanning without that cost?

## Decision Drivers

* Alerts on main must still come from every change, and from advisories that appear without one.
* The required check set of ADR 0079 must keep reporting, so a required check never stalls the merge queue.
* Runner minutes are shared with the checks that gate a merge.

## Considered Options

* Run CodeQL on every pull request head (today)
* Run it on push to main, in the merge queue and weekly
* Run it only weekly

## Decision Outcome

Chosen option: "push to main, in the merge queue and weekly". The `codeql` job of `security.yml` runs on a push to
main, on the weekly schedule, and on a pull request only when it is a merge-queue pull request: its head branch starts with `mergify/merge-queue/`, the head is in this repository and `mergify[bot]` is the author (the guard of ADR 0222, because a pull request author controls the branch name). On
any other pull request head the job is skipped by its job-level condition, not by a workflow-level `paths` filter, so
the check keeps its name and reports as skipped: the required check set of ADR 0079 is unchanged and nothing waits for a
check that never reports. The job keeps the runner list `[self-hosted, rh-linux]`; which host serves it is the
runners' labelling, not the workflow's.

### Consequences

* Good, because a pull request no longer pays for a scan that the merge queue repeats on the same change.
* Good, because the 3,650 minutes in three days no longer compete with the required checks.
* Bad, because a CodeQL finding in a pull request is seen when it enters the queue, not when its head is pushed.

### Confirmation

`security.yml` carries the job-level condition and `TestWorkflows_onlySelfHostedRunners` keeps the runner list to
`[self-hosted, rh-linux]`; a pull request head other than a merge-queue branch shows `codeql` as skipped.

## Pros and Cons of the Options

### Run CodeQL on every pull request head (today)

* Good, because a finding shows as soon as a head is pushed.
* Bad, because it took about 3,650 runner-minutes in three days, ahead of the checks that gate a merge.

### Run it on push to main, in the merge queue and weekly

* Good, because every change is scanned when it enters the merge queue and again on main (the queue does not wait for the result: `.mergify.yml` does not require `codeql`, and this decision does not add that).
* Good, because the check keeps its name and reports as skipped, so the required set is unchanged.
* Bad, because a finding comes at the queue, not at the push.

### Run it only weekly

* Good, because it is the cheapest.
* Bad, because a change would land unscanned for up to a week.

## More Information

Amends [ADR 0079](0079-ci-and-release-jobs-run-on-self-hosted-runners-only.md). The numbers are from the ops review of 7 to 10 December 2026.
