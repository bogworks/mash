---
status: accepted
date: 2026-12-03
decision-makers: Randy Bias (mash maintainer)
---

# Queue jobs run on the mash-queue runners

Amends: ADR-0079

## Context and Problem Statement

The merge queue runs the required checks (`pr-check`, which needs `changes`, `test`, `reproducible`, `adr-numbers` and
`docs-lint`, and `lint`) on a draft pull request whose head branch is `mergify/merge-queue/<name>`. Those runs shared the
`rh-linux` and `rh-gate` runners with the runs of ordinary pull requests, so a queue run waited behind them, and a burst
of pull-request pushes slowed every merge. How do queue runs get runners of their own without leaving self-hosted
runners?

## Decision Drivers

* A queue run must not compete with pull-request runs for runners.
* Every job stays on a self-hosted runner, with no GitHub-hosted fallback ([ADR 0079](0079-ci-and-release-jobs-run-on-self-hosted-runners-only.md)).
* The guard test must stay strict: no variable, no free-form fallback.

## Considered Options

* One conditional `runs-on` that picks `[self-hosted, mash-queue]` for a merge-queue head branch
* Add more `rh-linux` and `rh-gate` runners
* A separate workflow file for queue runs

## Decision Outcome

Chosen option: "One conditional `runs-on`". Each job the queue requires (below) writes its `runs-on` as exactly:

```yaml
runs-on: ${{ startsWith(github.head_ref, 'mergify/merge-queue/') && github.event.pull_request.head.repo.full_name == github.repository && github.event.pull_request.user.login == 'mergify[bot]' && fromJSON('["self-hosted","mash-queue"]') || fromJSON('["self-hosted","rh-linux"]') }}
```

with `rh-gate` in place of `rh-linux` for a gate job. When the pull request head branch starts with
`mergify/merge-queue/`, its head repository is this repository, and its author is `mergify[bot]`, the job runs on a
runner labelled `mash-queue`; otherwise it keeps today's list. Two runners carry
`mash-queue` and no `rh-linux` or `rh-gate` label, so a pull-request run cannot take them and a queue run cannot take the
others.

The jobs are `changes`, `test`, `reproducible`, `adr-numbers`, `docs-lint` and `pr-check` of ci.yml, and `changes` and
`lint` of lint.yml. `label-reset`, `adr-lint`, `conformance`, the security jobs, release.yml, nightly.yml and
scorecard.yml are unchanged.

**Why three conditions.** A pull request's author controls its head branch name, so the name alone would let an ordinary
pull request, or a fork's, name a branch `mergify/merge-queue/x` and occupy the dedicated queue runners. The same guard as
`adr-lint.yml` applies: the head repository must be this repository and the pull request's author must be `mergify[bot]`.
Both fields exist under `pull_request`; under `merge_group` they are empty, so that event keeps today's labels.

**`head_ref`, not `ref_name`.** Mergify's queue runs on a draft pull request, so the event is `pull_request`. There
`github.ref_name` is `<n>/merge`, which says nothing about the branch, and `github.head_ref` is the pull request's head
branch, which is the `mergify/merge-queue/` name. The expression uses `github.head_ref`.

**The `merge_group` event.** ci.yml also triggers on `merge_group`. There `github.head_ref` is empty, so a merge-group run
keeps today's labels. Mash's queue does not use merge groups; if it ever does, this ADR must be amended to name the
branch of that event.

**No runner means queued.** If no runner labelled `mash-queue` is online, a queue job waits for one. It never moves to a
`rh-linux`, `rh-gate` or GitHub-hosted runner, so the queue fails closed, as it does with no gate runner
([ADR 0086](0086-the-queue-s-gate-jobs-run-on-small-dedicated-gate-runners.md)).

This amends ADR 0079: its rule of a literal list and no `||` now has this one exception, the form above and no other. The
guard test accepts only that exact string, whose first array is `["self-hosted","mash-queue"]` and whose second is the
linux or the gate list, and which carries both extra conditions; a form missing the repository or the author check, or naming another author, a hosted label, a variable, another prefix, `ref_name` or any other fallback inside or beside it is
still refused.

**This departs from ADR 0086 inside the queue.** ADR 0086 kept the queue's gate jobs on their own small
runners. In the queue the gate jobs (`changes`, `docs-lint`, `pr-check`) now pick `mash-queue`, the same label as the jobs
that run code (`test`, `reproducible`, `adr-numbers`), so on a reused runner a test job can leave a process or files that a
later gate job meets. Accepted for now, rated Medium: the code in a queue draft is the head that was already reviewed,
merged by Mergify, and a third runner label is a new resource for operations to create. The way back is a label for the
gate form alone, tracked in issue #2159; ADR 0086 holds outside the queue, where the gate jobs still use `rh-gate`.

### Confirmation

`TestWorkflows_onlySelfHostedRunners` reads every workflow and refuses any `runs-on` that is not a literal list or this
form; `TestSelfHostedGuard_catchesEachViolation` includes cases with a hosted label inside the form.
`TestGateJobsUseGateRunners` counts a gate job in the form as a gate job, and
`TestActionlintConfig_declaresEveryCustomLabel` requires `mash-queue` in `.github/actionlint.yaml`.

### Consequences

* Good, because a queue run starts at once and does not wait behind pull-request runs, and the reverse.
* Good, because nothing outside self-hosted runners can be named, and the guard test stays an exact match.
* Bad, because two runners are a small pool: a batch of two heavy jobs runs them side by side, no more.
* Bad, because with no `mash-queue` runner online the queue stalls until one returns.
* Bad, because inside the queue the gate jobs share runners with the code-running jobs, which ADR 0086 kept apart (#2159).

## Pros and Cons of the Options

### One conditional `runs-on` (chosen)

* Good, because one file per workflow stays the source, and the choice is by head branch alone.
* Bad, because it is the first `runs-on` that is not a literal list.

### Add more `rh-linux` and `rh-gate` runners

* Good, because nothing in the workflows changes.
* Bad, because a burst of pull-request runs still fills the pool the queue needs.

### A separate workflow file for queue runs

* Good, because each file keeps literal lists.
* Bad, because the jobs are written twice and the `pr-check` and `lint` check names must come from one run only.

## More Information

* Amends [ADR 0079](0079-ci-and-release-jobs-run-on-self-hosted-runners-only.md); builds on
  [ADR 0086](0086-the-queue-s-gate-jobs-run-on-small-dedicated-gate-runners.md).
* Guard: `internal/release/workflows_selfhosted_test.go`. Related: [docs/branch-protection.md](../branch-protection.md),
  [docs/release.md](../release.md).
