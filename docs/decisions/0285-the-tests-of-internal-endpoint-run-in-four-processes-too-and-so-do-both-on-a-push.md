---
status: accepted
date: 2026-12-24
decision-makers: the mash maintainers
---

# The tests of internal/endpoint run in four processes too, and so do both slow packages on a push

## Context and Problem Statement

[ADR 0275](0275-the-tests-of-cmd-mashctl-run-in-four-processes-that-together-are-the-whole-list.md) splits the tests of
`cmd/mashctl` over four processes in the full suite. `internal/endpoint` is slow for the same reason: few of its tests call
`t.Parallel`, so one process runs almost all of them one after the other. And the push job of
[ADR 0274](0274-a-pull-request-push-tests-the-packages-the-change-can-affect.md) still ran `cmd/mashctl` in one process. How
do both packages take less time, in the full suite and on a push?

## Decision Drivers

* Every test that ran before still runs, once, and a mistake in the split fails the job instead of skipping a test.
* One implementation of the split and of its check.
* The tests, their build tags, environment and timeouts stay as they are.

## Considered Options

* A. `scripts/ci-test-parts` takes `-split` more than once, and the push job runs both packages through it.
* B. One `ci-test-parts` command for each package in the full suite.
* C. A split of its own in `scripts/ci-test-changed`.
* D. Mark the tests of `internal/endpoint` `t.Parallel`.

## Decision Outcome

Chosen option: A.

* **The full suite.** The untagged step of `.github/actions/go-test` names `cmd/mashctl` and `internal/endpoint` with
  `-split`. Each package has four processes, and the eight run beside the `go test` of the other packages. Every package's
  binary is built and every division checked before any test runs. The policy step does not change: it does not test
  `internal/endpoint`.
* **The push.** `scripts/ci-test-changed` runs `scripts/ci-test-parts` of the checkout where it chose `cmd/mashctl` or
  `internal/endpoint`. `internal/endpoint` goes in one command with the other chosen packages. `cmd/mashctl` keeps a command
  of its own, after that one, because it leaves tests out.
* **The tests a push leaves out.** `ci-test-parts` has a `-skip` that means what `go test -skip` means, for a pattern without
  a slash. The list that must be divided is the binary's list without what the pattern matches.
* The slow tests of a changed test file of `cmd/mashctl` still run in one `go test -run` process, after the parts.
* **One data race the split showed.** In one part the race detector failed `TestPromptWorkingKeepaliveAndTimeout`, which
  changes `PromptKeepalive` and `PromptTimeout`: the goroutine of an earlier test's prompt had read them. `StartService`
  now reads both once, and the prompts of that service use what it read. The values and the tests stay as they were.

### Consequences

* Good, because the two longest untagged packages no longer run one test at a time.
* Good, because a test added to either package lands in a part by itself, on a push too.
* Bad, because the untagged job has eight test processes, built with the race detector, beside the other packages. Its peak of
  CPU and memory is higher, and a test that depends on time can fail more often on a busy runner.
* Bad, because tests of `internal/endpoint` can now run at the same moment in different processes. They must not share a
  fixed port or a fixed path outside their temporary folder. Today each starts its own server on a port the system chooses.
* Bad, because the push job builds `ci-test-changed` from the base revision but `ci-test-parts` from the checkout, as the
  full suite does. A pull request that changes `ci-test-parts` changes how its own push runs the two packages.
* Neutral, because `go test` runs a few vet checks before the tests and a test binary does not. The full suite runs `go vet`;
  the push job no longer checks these two packages with any.

### Confirmation

In `scripts/ci-test-parts`: `TestRun_twoSplitPackages` compares what ran with what `go test` ran for two split packages, with
and without `-skip`; `TestRun_twoSplitPackagesFailure` has a failure in either; `TestRun_refusesWrongPartsOfTheSecond` has a
test of the second package in no part, and no test of either runs. The cases of `scripts/ci-test-changed` state the commands,
and `TestRunTests` runs them with this repository's `ci-test-parts`. `TestGoTestAction_thePartsSplitTheSuite` in
`internal/release` states the command of the action.

## Pros and Cons of the Options

### A. One command that splits more than one package

* Good, because one list of packages, less the split ones, goes to `go test`: none can be named twice or forgotten.
* Bad, because eight processes start at once.

### B. One command for each package

* Good, because the command does not change.
* Bad, because the action would have to write the other packages' list without the split ones, or the two splits would run one
  after the other.

### C. A split of its own in `scripts/ci-test-changed`

* Good, because the command from the base revision would be all the push needs.
* Bad, because the split and its check would exist twice.

### D. Mark the tests `t.Parallel`

* Good, because it needs no command of ours.
* Bad, because tests that share package-level variables would race until each is rewritten.

## More Information

Extends [ADR 0275](0275-the-tests-of-cmd-mashctl-run-in-four-processes-that-together-are-the-whole-list.md) and
[ADR 0274](0274-a-pull-request-push-tests-the-packages-the-change-can-affect.md). The limits of the completion check are in
#2834 and stay as they are.
