---
status: accepted
date: 2026-12-26
decision-makers: the mash maintainers
---

# The macOS job of release.yml runs its tests in parts

## Context and Problem Statement

[ADR 0275](0275-the-tests-of-cmd-mashctl-run-in-four-processes-that-together-are-the-whole-list.md) splits the tests of `cmd/mashctl`
into four processes in the Linux test jobs, and says that the macOS job of `release.yml` keeps plain `go test`. There
`cmd/mashctl` is one process under `-race`, with a limit of 20 minutes. Run that way on the macOS test VM it took 31 minutes,
so the job could not pass.

## Decision Drivers

* The job must pass on the macOS runner, with every test run.

## Considered Options

* A. Run the job's tests through `scripts/ci-test-parts`, as the Linux jobs do.
* B. Keep plain `go test` with a longer `-timeout`.

## Decision Outcome

Chosen option: A. `test (macos)` of `release.yml` runs its tests through `scripts/ci-test-parts`, with `cmd/mashctl` and
`internal/endpoint` in four parts each
([ADR 0285](0285-the-tests-of-internal-endpoint-run-in-four-processes-too-and-so-do-both-on-a-push.md)),
30 minutes for each process, and a job limit of 60 minutes. This replaces one sentence of ADR 0275 as far as it names the
macOS job. `scripts/gate` keeps plain `go test`.

### Consequences

* Good, because no package's run time is the sum of all its tests in one process.
* Bad, because more processes load the Mac at once: it needs more CPU and memory at its peak, and a test that depends on time
  can fail there more often.

### Confirmation

The job itself, which runs on each release tag. The split and its checks are those of `scripts/ci-test-parts`.

## Pros and Cons of the Options

### A. Run the tests in parts

* Good, because the Linux jobs already run them this way.
* Bad, because the processes share one machine.

### B. A longer `-timeout`

* Good, because nothing else changes.
* Bad, because the job takes as long as the slowest package in one process, and the limit has to follow it.

## More Information

The measurement: `cmd/mashctl` in one process on a macOS VM, 1868 s under `-race`, 26 December 2026.
