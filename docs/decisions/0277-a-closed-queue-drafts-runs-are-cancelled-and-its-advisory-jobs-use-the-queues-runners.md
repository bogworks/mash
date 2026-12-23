---
status: accepted
date: 2026-12-23
decision-makers: the mash maintainers
---

# A closed queue draft's runs are cancelled, and its advisory jobs use the queue's runners

Amends: ADR-0222

## Context and Problem Statement

The merge queue tests a batch on a draft pull request, and since [ADR 0222](0222-queue-jobs-run-on-the-mash-queue-runners.md) the jobs a merge requires run there on the `mash-queue` runners. Two things still keep those jobs and the others waiting:

* When Mergify closes a draft without merging it, the draft's runs go on. On 23 December a closed draft still started its two test jobs and `reproducible` on the queue's runners, and the test jobs ran until someone cancelled them, 19 minutes after the close. `test (linux)` of the next draft had waited 18 minutes and started one second later.
* `govulncheck`, `codeql` and `policy-tests` of a draft wait for the `rh-linux` runners, behind the runs of ordinary pull requests. On the same day `policy-tests` of one draft waited 28 minutes to run for 10 seconds.

How do a draft's runs start soon and end with the draft?

## Decision Drivers

* A runner should not work on a result that nobody reads.
* The release gate and the `changes` job of `ci.yml` read the draft's run on a merged commit: its results must stay.
* A pull request's author controls the name of its branch.

## Considered Options

* Cancel a draft's unfinished runs when it closes, and give its advisory jobs the queue's runners.
* A larger pool of runners.
* Drop the three advisory jobs from the draft.

## Decision Outcome

Chosen: "Cancel a draft's unfinished runs when it closes, and give its advisory jobs the queue's runners", because it frees the runners the next draft waits for and needs no new ones.

**Cancel.** `queue-draft-runs.yml` runs when a pull request closes, on a gate runner, with `actions: write` as its only permission and no checkout. Its job runs only for Mergify's own draft, by the three checks of ADR 0222: the branch starts with `mergify/merge-queue/`, the head is in this repository, and the author is `mergify[bot]`. It cancels every run of exactly that branch that has not ended, except its own. A run that ended meanwhile is no error. Any other refusal fails the job, after the other runs were tried.

**Merged drafts too.** Nothing later needs a run that is unfinished when its draft merges:

* Mergify merges only after `pr-check` succeeded, and in the default queue also `full-tier`. Both wait for `test (linux)`, `test (linux, policy)` and `reproducible`. A cancelled run keeps the results of its finished jobs, and these are what `changes` and the release gate read on the commit.
* The push to `main` runs `lint.yml`, `security.yml` and `policy-tests.yml` itself, and reads nothing from the draft's runs of them.
* `adr-lint` does not run on a draft.

**Runners.** `govulncheck`, `codeql` and `policy-tests` take the `runs-on` form of ADR 0222: on a draft they run on `[self-hosted, mash-queue]`, everywhere else on `[self-hosted, rh-linux]` as before. This replaces what ADR 0222 and [ADR 0251](0251-codeql-runs-on-push-to-main-in-the-merge-queue-and-weekly-not-on-pull-request-heads.md) say of their runners. The `changes` job of `security.yml` stays on the gate runners. `conformance` never runs on a draft and is unchanged.

### Consequences

* Good, because a closed draft gives its runners back at once, not when its tests end.
* Good, because a draft's advisory jobs no longer wait behind ordinary pull requests.
* Bad, because the advisory jobs share the queue's few runners with the jobs a merge waits for. `codeql` took one to six minutes on recent drafts, so a required job can start that much later.
* Bad, because every `mash-queue` runner must carry the pinned `govulncheck` and the CodeQL tools. The job fails on a runner without them, and no merge waits for it, so nothing but the red check shows it.
* Neutral, because `pr-check` and `full-tier` still run in a cancelled run (`always()`). Each takes a queue runner for a few seconds.
* Neutral, because a merged commit can show a cancelled check of its draft beside the same check of the push to `main`.

### Confirmation

`internal/release/workflows_queuedraft_test.go` pins the workflow's trigger, permission, guard and runner, runs its script against a stand-in for `gh`, and lists the jobs that use the queue's runners.

## Pros and Cons of the Options

### Cancel a draft's unfinished runs when it closes, and give its advisory jobs the queue's runners

* Good, because it is one small workflow and one line in each of three jobs.
* Bad, because one more workflow holds a write permission.

### A larger pool of runners

* Good, because nothing in the workflows changes.
* Bad, because the added runners would work on closed drafts as well.

### Drop the three advisory jobs from the draft

* Good, because the push to `main` runs them anyway.
* Bad, because a finding would show only after the merge.

## More Information

The release gate's rule is `evaluate` in `internal/release/docsonly.go`.
