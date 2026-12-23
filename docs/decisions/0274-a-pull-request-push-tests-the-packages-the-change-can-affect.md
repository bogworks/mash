---
status: accepted
date: 2026-12-23
decision-makers: the mash maintainers
---

# A pull request push tests the packages the change can affect

## Context and Problem Statement

Since [ADR 0273](0273-the-full-linux-suite-does-not-run-on-a-pull-request-push.md) the full Linux suite runs on the merge queue's draft and on `main`, not on a pull request push. With nothing in its place, a failing test or a data race shows first in the queue, where it costs a queue run and can delay the other pull requests of the batch. Most changes touch a few packages. What should a push test?

## Decision Drivers

* A failure the change itself causes should show on the push, before the review and the queue.
* The wait on a push must stay well under that of the full suite.
* The rule must be mechanical: nobody keeps a list of which tests belong to which files.
* Nothing may take the push's answer for the full run.

## Considered Options

* A job of its own that runs the tests of the changed packages and of what depends on them.
* The same, without what depends on them.
* No tests on a push.
* The full suite on every push.

## Decision Outcome

Chosen: "A job of its own that runs the tests of the changed packages and of what depends on them", because it catches most failures a change causes and leaves the full suite where it is.

The job is `test (changed)` in `ci.yml`. It runs on an ordinary pull request push that changes code, never on a queue draft or on `main`, with the race detector on. `pr-check` needs it: on such a push it must succeed, and a skip fails. Its name is no required check's, it is not in `release.RequiredChecks`, and `full-tier` does not read it.

`scripts/ci-test-changed` chooses, and prints each chosen package with the reason:

* A changed package, and every package whose build or tests import it, directly or through others. Imports are read for the build without tags and for the policy build. A file a package embeds, and a data file in its folder under `cmd/` or `internal/`, count as the package.
* A changed file that is not Go, under `spec/`, `docs/`, `plugin/`, `skills/`, `contracts/`, `scripts/`, `.claude-plugin/`, `changelog.d/` or `ci/`, and any Markdown file: the packages whose tests name the file, or a folder above it. The script finds the names in the text of the tests, including the shell tests that a Go test runs.
* `cmd/mashctl` runs without the tests that match `^(TestEndpoint|TestStrict|TestConformance$)`, even when it changed itself, to keep the push short. It is a list of what to skip, so a new test runs unless its name matches. The matching tests in a test file the change touches do run.
* The policy build is tested, in the same quick way, only when a file that only that build compiles changed, or a file of `internal/policycheck` or `internal/features`.
* `go.mod`, `go.sum`, `.github/`, the script itself, and any path the rule does not know: the full suite, both parts.

The job takes the script from the base revision, not from the pull request, as the `changes` job does with its classifier. A base without the script, and any error while choosing, mean the full suite.

### Consequences

* Good, because most test failures and data races show on the push that causes them.
* Good, because the wait stays short. The estimate for the median push is 10.6 minutes of tests; it has not been measured on the runners.
* Bad, because a push can pass and the queue still fail. The push does not catch:
  * a failure in the skipped `cmd/mashctl` tests: the life cycle of an endpoint (create, reissue, renew, delete and the rest), the strict tests and the conformance test, unless the change touches the file that holds them;
  * a failure that shows only in the policy build, when no file of that build alone changed. A change to a package that `cmd/mashctl` imports only in the policy build, such as `internal/policyapply`, runs that package's own tests and not the policy commands' tests;
  * a failure the rule does not see a path to: a test that reads other packages' source (the scans in `internal/portable`, `internal/ctlkeys` and `cmd/mash`), a file reached through a helper outside the tests or through a second script, a path a test puts together while it runs;
  * a clash with another pull request, which only the queue's combined commit shows.
* Neutral, because the queue's full run stays the gate. `full-tier` holds the merge to it, and the release gate reads the same checks as before.

### Confirmation

The tests of `scripts/ci-test-changed` run the command on a small repository, with at least one case for each branch of the rule. `internal/release` pins the job's condition, name and runner, runs its script against a base with, without and with a broken copy of the command, and runs `pr-check`'s script with each result of the job on a push, a queue draft, `main` and a merge group. `docs/ci-table.md` and its test list the job's events.

## Pros and Cons of the Options

### A job of its own that runs the tests of the changed packages and of what depends on them

* Good, because a break in a caller shows as well as one in the package.
* Bad, because a change to a package that most others import runs most of the suite.

### The same, without what depends on them

* Good, because it is faster.
* Bad, because a changed function's callers are where many failures show.

### No tests on a push

* Good, because it costs nothing.
* Bad, because every failure is found in the queue.

### The full suite on every push

* Good, because it misses nothing the queue would find in the pull request alone.
* Bad, because it is the cost ADR 0273 removed.

## More Information

Adds the push job that [ADR 0273](0273-the-full-linux-suite-does-not-run-on-a-pull-request-push.md) left for later. The parts of the full suite are those of [ADR 0270](0270-the-policy-tagged-tests-run-in-a-required-job-of-their-own.md).
