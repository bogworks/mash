---
status: accepted
date: 2026-12-26
decision-makers: the mash maintainers
---

# A job that only reads the pull request's tree may run on the gate runners

Amends: ADR-0086, ADR-0222

## Context and Problem Statement

[ADR 0086](0086-the-queue-s-gate-jobs-run-on-small-dedicated-gate-runners.md) gives the small `rh-gate` runners to four jobs: `label-reset`, `adr-lint`, and the `changes` and `pr-check` jobs of `ci.yml`. More have joined them since. One is `docs-lint`, which is a check of its own and not part of the gate's verdict, so the list of four no longer says who may run there.

`adr-numbers` takes about 11 seconds and `pr-check` waits for it. [ADR 0222](0222-queue-jobs-run-on-the-mash-queue-runners.md) has it on `rh-linux`, off the queue's draft. There it shares three runners with `test (changed)`, which takes 35 minutes and more. On 26 December it waited up to 17 minutes behind three such tests.

Which jobs may use the gate runners?

## Decision Drivers

* Gate runners also run `label-reset`, which holds a token that can edit labels. Nothing from a pull request may be built or run there.
* A check of seconds should not wait behind tests of half an hour.
* A heavy job must not be able to take a gate runner.

## Considered Options

* A rule: a job may use the gate runners when it only reads the pull request's tree.
* Keep `adr-numbers` on `rh-linux`.
* More `rh-linux` runners.

## Decision Outcome

Chosen: "A rule: a job may use the gate runners when it only reads the pull request's tree", because the short check stops waiting and the gate runners stay as safe as they are.

**The rule.** A job may run on `[self-hosted, rh-gate]` when it does no more with the pull request's tree than read it, with a checker built from the base revision. It builds and runs nothing from the pull request. The gate's own jobs stay there as before.

**`adr-numbers`** moves to `rh-gate` under this rule, as `docs-lint` did before. It checks out the pull request and the base revision side by side, builds `scripts/adrlint` from the base and runs it over the pull request's tree. On the merge queue's draft it runs on `mash-queue`, as ADR 0222 says.

**The base revision** is the pull request's base commit, a merge group's base commit, or on a push to `main` the pushed commit itself.

**The list** of jobs on the gate runners is the one in `TestGateJobsUseGateRunners`. A job joins it in a reviewed change to that test. This replaces "exactly the four gate jobs" in ADR 0086 and the place of `adr-numbers` in ADR 0222.

### Consequences

* Good, because `adr-numbers`, and `pr-check` behind it, no longer wait for a test to end.
* Good, because a pull request cannot change the checker it is judged by.
* Bad, because a pull request that changes `scripts/adrlint` is judged here by the old checker. The checker's own tests run in the test jobs, and the new one judges from the next pull request on.
* Bad, because a checker that is broken on `main` fails this job on every pull request, also on the one that repairs it.

### Confirmation

`TestGateJobsUseGateRunners` and `TestQueueJobsUseQueueRunners` pin the runners. `TestGateCheckersComeFromTheBaseRevision` pins where the checkers of `docs-lint` and `adr-numbers` come from, and that neither job runs anything from the pull request's checkout.

## Pros and Cons of the Options

### A rule: a job may use the gate runners when it only reads the pull request's tree

* Good, because it answers the question for the next short check too.
* Bad, because whether a job only reads is judged in review; the test covers the jobs it names.

### Keep `adr-numbers` on `rh-linux`

* Good, because nothing changes.
* Bad, because every pull request waits for it when the test runners are busy.

### More `rh-linux` runners

* Good, because every job gains.
* Bad, because a burst of tests fills those as well.

## More Information

The jobs are in `.github/workflows/ci.yml`; [docs/branch-protection.md](../branch-protection.md) describes the runners.
