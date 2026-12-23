---
status: accepted
date: 2026-12-23
decision-makers: the mash maintainers
---

# The tests of cmd/mashctl run in four processes that together are the whole list

## Context and Problem Statement

[ADR 0270](0270-the-policy-tagged-tests-run-in-a-required-job-of-their-own.md) gave the policy-tagged tests a job of their own.
In both Linux test jobs `go test` tests the packages side by side, but it runs one package as one process, and the tests of
`cmd/mashctl` run one after the other in it: none calls `t.Parallel`, and many swap package-level variables for the time of a
test. By the figures in #2600 that package is the longest of the policy-tagged step and among the three longest of the
untagged one, so a job cannot end before it does, whatever else is split. How does `cmd/mashctl` take less of the job without a
test dropping out?

## Decision Drivers

* Every test that ran before still runs, once, and a mistake in the split fails the job instead of skipping a test.
* No list of tests or packages to maintain: a new test must run without anyone adding it to a part.
* The tests themselves do not change.
* The required checks stay the ones the release gate and the merge queue know.

## Considered Options

* A. One command in the existing step runs the package's test binary in four processes, by a split computed from its test list.
* B. A matrix of jobs, one part each.
* C. Mark the tests `t.Parallel`.
* D. Fixed `-run` patterns in the workflow.
* E. Leave the package in one process.

## Decision Outcome

Chosen option: A. The action `.github/actions/go-test` runs `scripts/ci-test-parts` where it ran `go test`, for both parts of ADR 0270:

* **The list comes from the binary.** The command builds the package's test binary once, with `-race` and the tags given, and asks
  it for its tests with `-test.list`. Test number i goes to process i modulo four. The list is in the order of the source
  files, so neighbouring tests, which are often alike, go to different processes.
* **The split is checked before anything runs.** The command asks the binary which tests each process's `-test.run` pattern
  selects. Unless every listed test is selected by exactly one process, and nothing else is, it fails and runs no test.
* **Each process runs as `go test` would run it**: in the package's folder, with `-test.count=1`, `-test.paniconexit0` and the
  30 minute timeout. Each has a temporary folder of its own. The command fails if a process exits with an error, outlives its
  timeout, or ends without the `PASS` line.
* **The other packages** run in one `go test -count=1 -race` beside the four processes. They are what `go list` gives for the
  patterns in the step, less `cmd/mashctl`, so a new package is tested as before.

The jobs, their names and the required checks do not change. The macOS job of `release.yml` and `scripts/gate` keep plain `go test`.

### Consequences

* Good, because the four processes share what one process did alone, and no job or runner is added.
* Good, because a test added to `cmd/mashctl` lands in a process by itself.
* Bad, because the job has more processes at a time, so it needs more CPU and memory at its peak. A runner with none to spare
  gains less, and a test that depends on time can fail there more often.
* Bad, because two tests of the package can now run at the same moment in different processes. They must not share a fixed port or
  a fixed path outside their temporary folder, which tests of different packages could not share before either.
* Bad, because CI runs a command of ours, not `go test`, and that command has to be tested like any other gate.
* Neutral, because the split is by count, not by duration, so the four processes do not end together.

### Confirmation

In `scripts/ci-test-parts`: `TestRun_whatGoTestRuns` compares, on a small module, what the command ran with what
`go test -count=1 -race` ran, before and after a test is added; `TestRun_failures` has a process or another package go wrong in
eight ways; `TestRun_refusesWrongParts` and `TestCheckParts` have a test in no part, in two, or unknown. In `internal/release`:
`TestGoTestAction_thePartsSplitTheSuite` states the commands of each part with their packages and flags, and
`TestWorkflows_goCacheStepInTheSharedTestAction` refuses an `if` or a `continue-on-error` on the steps that call the action.

## Pros and Cons of the Options

### A. Four processes in the existing step

* Good, because nothing outside the step changes, and the binary is built once.
* Bad, because the four processes and the other packages share one runner.

### B. A matrix of jobs

* Good, because each part has a runner to itself.
* Bad, because every part repeats the set-up and the build, and takes a runner while others wait.
* Bad, because each job is one more name for `pr-check` and the release gate to require, and no job sees whether the others
  together ran every test.

### C. Mark the tests `t.Parallel`

* Good, because it needs no command of ours.
* Bad, because the tests swap package-level variables, so they would race until each is rewritten.

### D. Fixed `-run` patterns

* Good, because it is plain `go test`.
* Bad, because a new test that no pattern matches is not run, and nothing says so.

### E. Leave the package in one process

* Good, because nothing changes.
* Bad, because the package keeps setting the least time the policy job can take.

## More Information

* The first step of #2600 is [ADR 0270](0270-the-policy-tagged-tests-run-in-a-required-job-of-their-own.md). The two tests in
  `internal/release` close the test gaps of #2777. Related: [ADR 0084](0084-ci-warms-go-caches-from-a-read-only-seed.md).
