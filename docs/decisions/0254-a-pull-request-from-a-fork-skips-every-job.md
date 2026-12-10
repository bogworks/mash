---
status: accepted
date: 2026-12-10
decision-makers: Randy Bias (mash maintainer)
---

# A pull request from a fork skips every job

Amends: ADR-0079

## Context and Problem Statement

[ADR 0079](0079-ci-and-release-jobs-run-on-self-hosted-runners-only.md) runs every job on self-hosted runners and lets
a pull request from a fork use the same labels as any other event, held only by the repository's setting that waits for
a person to approve an outside contributor's run. The maintainer's standing order is that CI runs on self-hosted runners
only and that a fork pull request skips its jobs. Once a person approves the run, fork code starts on a runner the
maintainers operate. How does the workflow keep to the order?

## Decision Drivers

* No code from outside the repository starts on a self-hosted runner.
* The setting that holds a run for approval is a repository setting, and it is not in the workflows.
* A check that never reports must not stall a merge.

## Considered Options

* Run a fork pull request on the self-hosted labels once a person approves it (ADR 0079)
* Skip every job of a fork pull request in the workflow

## Decision Outcome

Chosen option: "skip every job of a fork pull request". A job of a workflow that a `pull_request` starts carries, in
its job-level `if`, the condition that the event is not a pull request or that the pull request's head repository is this repository
(`github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository`). A job that
has no such condition needs one that has, and a job that needs a skipped job is skipped with it. A fork pull request
therefore shows every job as skipped and no runner takes it. A change from a fork is landed by a maintainer who pushes
it to a branch of this repository, where it runs like any other pull request.

A test (`TestWorkflows_forkPullRequestsSkip`) reads every workflow that a `pull_request` starts and fails for a job
that has neither the condition nor a `needs` on a job that does.

### Consequences

* Good, because no fork code starts on a self-hosted runner, whatever the approval setting says.
* Good, because the rule is in the workflows, not only in a repository setting.
* Bad, because an outside contributor sees no check result on their pull request until a maintainer pushes it to a branch here.

### Confirmation

The test above, and a fork pull request showing every job as skipped.

## Pros and Cons of the Options

### Run a fork pull request on the self-hosted labels once a person approves it (ADR 0079)

* Good, because a contributor gets check results.
* Bad, because approved fork code runs on a runner the maintainers operate, against the standing order.

### Skip every job of a fork pull request in the workflow

* Good, because it keeps to the order and does not depend on a setting.
* Bad, because a contributor gets no check result from CI.

## More Information

Amends [ADR 0079](0079-ci-and-release-jobs-run-on-self-hosted-runners-only.md), which keeps its other decisions: literal
runner labels, no fallback, the Scorecard exception of [ADR 0189](0189-the-scorecard-workflow-is-the-one-job-that-runs-on-a-github-hosted-runner.md).
The `adr-lint` and `label-reset` workflows, which a `pull_request` also starts (ADR 0223), are covered by the same rule.
