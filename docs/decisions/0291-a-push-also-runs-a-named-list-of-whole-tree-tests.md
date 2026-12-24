---
status: accepted
date: 2026-12-24
decision-makers: the mash maintainers
---

# A pull request push also runs a named list of the tests that read the whole tree

Amends: ADR-0274

## Context and Problem Statement

[ADR 0274](0274-a-pull-request-push-tests-the-packages-the-change-can-affect.md) chooses the packages a push tests by what
imports the changed packages and by which tests name a changed path. A test that reads the source of the whole tree does
neither for the Go files it checks, and ADR 0274 lists that as a failure a push does not catch. PR #2965 was green on
its push and would have failed `TestAccountWritersAreListed` in the merge queue. How should a push run such tests?

## Decision Drivers

* A failure the change itself causes should show on the push.
* The wait on a push must stay short.

## Considered Options

* A named list of the whole-tree tests, run when non-test Go changes.
* Run every test of the packages that hold them.
* Leave them to the merge queue.

## Decision Outcome

Chosen: "A named list of the whole-tree tests, run when non-test Go changes", because it closes the gap for these tests
and runs no other test of their packages for it.

When a Go file under `cmd/`, `internal/` or `scripts/` that is no test is added, changed, deleted or renamed,
`scripts/ci-test-changed` also runs these six, one rule for all of them:

* `TestNoForeignToolInSource` in `cmd/mash`
* `TestAccountWritersAreListed` in `internal/ctlkeys`
* `TestS5AT010_ImportBansAndConstructionCount` in `internal/endpoint`
* `TestNoReleaseCodeImportsFixture` in `internal/natsfixture`
* `TestPortableCode` in `internal/portable`
* `TestAT018NoZoneTokensOutsideTheAllowList` in `internal/release`

A package the change chooses anyway runs its tests as ADR 0274 says, and its listed test is not run a second time.

### Consequences

* Good, because a break of one of these six shows on the push.
* Bad, because this is a list somebody keeps, against ADR 0274's driver that nobody keeps a list of which tests belong
  to which files. It is six names, and a new whole-tree test must be added to it by hand, or a push does not run it for
  the files it only reads.
* Bad, because a change under one of the three folders runs a listed test even when that test does not read the folder.
* Neutral, because other files a whole-tree test reads do not run it, and the merge queue's full run stays the gate.

### Confirmation

`TestTreeTestsExist` in `scripts/ci-test-changed` fails when a listed test is not in its package, so a rename cannot
leave `-run` matching nothing. It does not find a whole-tree test that is missing from the list.
`TestChooseTreeTests` checks which changes run the listed tests.

## Pros and Cons of the Options

### A named list of the whole-tree tests, run when non-test Go changes

* Good, because it adds only those tests to a push.
* Bad, because the list is kept by hand.

### Run every test of the packages that hold them

* Good, because a new whole-tree test in one of those packages needs no new name.
* Bad, because `internal/endpoint` and the other packages would be tested in full on nearly every push of Go code.

### Leave them to the merge queue

* Good, because there is nothing to keep.
* Bad, because the failure costs a queue run.

## More Information

Amends ADR 0274 (which tests a push runs); the rest of it stands. The list is `treeTests` in
`scripts/ci-test-changed/main.go`.
