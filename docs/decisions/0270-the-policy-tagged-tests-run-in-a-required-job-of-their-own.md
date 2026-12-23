---
status: accepted
date: 2026-12-23
decision-makers: the mash maintainers
---

# The policy-tagged tests run in a required job of their own

Amends: ADR-0079, ADR-0084, ADR-0123, ADR-0160, ADR-0222

## Context and Problem Statement

`test (linux)` ran two things one after the other: `go vet` and `go test -race` on the whole tree, then the same on the three
packages built with the `policy` tag ([ADR 0231](0231-mashctl-policy-check-is-switched-on-by-the-policy-feature-and-the-feature-is-not-named-in-the-unknown-name-warning.md)).
On 2026-12-21 the first took about 22 minutes and the second about 13, so every pull request and every merge-queue batch
waited about 35 minutes for one job (#2600). How does that wait get shorter without a test dropping out of what gates a merge
and a release?

## Decision Drivers

* Every test that gated before must still gate, and run once per run.
* No list of packages to maintain: a new package must be tested without anyone adding it to a job.
* The release gate judges the check runs on the candidate commit by name, so it must know every job that holds tests.

## Considered Options

* A. A second job for the policy-tagged step, required as the first one is.
* B. Split the untagged packages over several jobs.
* C. A second job that only `pr-check` waits for, not named in `release.RequiredChecks`.
* D. Leave the job as it is.

## Decision Outcome

Chosen option: A. `ci.yml` has the job `test-policy`, named exactly `test (linux, policy)`. It has the `needs`, the `if` and
the `runs-on` of `test`, and a timeout of 45 minutes, above the 30 minutes `go test` allows one package.

* **One action, two parts.** `.github/actions/go-test` takes the input `part`: `test` passes `untagged`, `test-policy` passes
  `policy`, and the nightly `test (linux, eph)` passes nothing and runs both. A part is skipped only when the other one is
  named, so a mistyped value runs both and drops nothing.
* **`pr-check` needs it.** `pr-check` passes when the job succeeded, or was skipped because `changes` said the change is
  docs-only. A failure, a cancellation, or a skip while code changed or with no answer from `changes` fails it. The queue and
  the ruleset wait for `pr-check`, so `.mergify.yml` and the ruleset do not change.
* **The release gate requires it.** `release.RequiredChecks` is `test (linux)`, `test (linux, policy)`, `reproducible`. The gate
  would otherwise accept a commit whose policy-tagged tests failed.

What this amends: the required check names of ADR 0079; the jobs that warm the `race` caches (ADR 0084); "both jobs run the same
steps" (ADR 0123: the nightly job now runs what the two jobs of `ci.yml` run together); the jobs a pull request and a queue draft
run (ADR 0160); and the jobs that pick `mash-queue` on a queue draft (ADR 0222). Their other rules hold unchanged.

### Consequences

* Good, because the longest Linux test job is about 22 minutes instead of about 35.
* Good, because the split is by step, so no package list decides what is tested.
* Bad, because a run takes one runner more, and the set-up steps and the compilation of the shared packages happen twice.
* Bad, because the two `mash-queue` runners now take three heavy jobs on a queue draft (ADR 0222): one of them waits. Even at the
  timeouts (75, 45 and 30 minutes) two runners finish within the queue's 100 minutes.
* Neutral, because a commit from before this change has no `test (linux, policy)` run, so a release gate built from this change on
  refuses it as a candidate. The change is code, so a docs-only head above it is never judged by a commit below it.

### Confirmation

In `internal/release`: `TestGoTestAction_thePartsSplitTheSuite` (the two parts together run what `all` runs, each command once),
`TestWorkflows_goCacheStepInTheSharedTestAction` (which job runs which part), `TestCI_prCheckPolicyVerdict` (each result of the job
against each answer of `changes`), `TestCI_producesTheCheckNamesTheGateRequires`, and `TestCITable_matchesTheWorkflows`. In
`scripts/releasecheck`: `TestCheck_refusals`.

## Pros and Cons of the Options

### A. A second job for the policy-tagged step

* Good, because it is the step that existed, moved, and nothing has to be kept in balance.
* Bad, because the untagged job stays as long as its slowest packages.

### B. Split the untagged packages over several jobs

* Good, because it could shorten the run further.
* Bad, because it needs a list of packages, and a package missing from it is not tested.

### C. A second job that only `pr-check` waits for

* Good, because the release code does not change.
* Bad, because the release gate reads the named checks, not `pr-check`, so it would no longer see the policy-tagged tests.

### D. Leave the job as it is

* Good, because nothing changes.
* Bad, because every change waits for the two steps in a row.

## More Information

* The table of jobs by event is [docs/ci-table.md](../ci-table.md); the settings are in
  [docs/branch-protection.md](../branch-protection.md). Related:
  [ADR 0079](0079-ci-and-release-jobs-run-on-self-hosted-runners-only.md),
  [ADR 0084](0084-ci-warms-go-caches-from-a-read-only-seed.md),
  [ADR 0123](0123-an-advisory-shadow-test-job-runs-on-ephemeral-runners-under-a-fourth-label-list.md),
  [ADR 0160](0160-macos-runs-on-tagged-releases-only-and-the-ephemeral-pilot-runs-nightly.md),
  [ADR 0222](0222-queue-jobs-run-on-the-mash-queue-runners.md).
