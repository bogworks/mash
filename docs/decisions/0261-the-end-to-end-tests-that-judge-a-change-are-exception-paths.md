---
status: accepted
date: 2026-12-22
decision-makers: mash-lead <!-- adrlint:allow vocabulary -->
---

# The end-to-end tests that judge a change are exception paths <!-- adrlint:allow vocabulary -->

Amends: ADR-0182

## Context and Problem Statement

[ADR 0182](0182-pull-requests-on-exception-paths-need-the-lead-approved-label-to-queue.md) makes a pull request that <!-- adrlint:allow vocabulary -->
touches an exception path wait for the `lead-approved` label before it enters the queue. Its list leaves out the <!-- adrlint:allow vocabulary -->
end-to-end tests and the scripts that run them. An agent whose change is judged by one of those tests can edit the test
in the same pull request, and it queues without the lead's approval (the `default` queue still requires `codex-review`). <!-- adrlint:allow vocabulary -->
Who may change what a change is judged by?

## Decision Drivers

* What a change is judged by is not edited by the agent whose change is judged without a second approval.
* The stop must be mechanical, as in ADR 0182: a path list the queue evaluates.
* Every other pull request still queues by itself.

## Considered Options

* Leave the end-to-end tests off the list.
* Add their directories and files to the exception paths.

## Decision Outcome

Chosen option: "add their directories and files to the exception paths". The regex of ADR 0182, the same text in the `default` and
`docs` queues, also matches every file under these directories, which hold the end-to-end tests and their run scripts:

* `scripts/policye2e/`
* `scripts/mailmodee2e/`
* `scripts/liveat/`
* `scripts/ownerproof/`
* `scripts/replayproof/`
* `scripts/storedmail/`
* `scripts/upgradeproof/`
* `scripts/policymigrate/live/`: the migration's live run, with its own PASS checks. The rest of
  `scripts/policymigrate/` is the migration tool and is not matched.

It also matches one file, `internal/endpoint/stored_dup_oracle_test.go`: `scripts/storedmail/at006.sh` copies the pull
request's version of it as the oracle for both sides.

Each directory is matched as a directory, so a file or folder whose name only starts the same way is not matched. The rest of
ADR 0182 is unchanged: the label is removed on every push.

**Known limit.** All lanes share one GitHub account, and the approver is an agent. The label is a convention, not <!-- adrlint:allow vocabulary -->
authentication: nothing stops the author of a change from setting it. The planner accepted that for the pilot.

**Known limit.** The list does not cover every file that judges a change. `internal/testenv`, the shared server harness
that some proofs start through, is not an exception path, because ordinary tests use it too.

### Consequences

* Good, because a change to a test that judges a change needs a second approval.
* Bad, because an ordinary change to these tests, such as a new case beside a new feature, now waits for the label.
* Bad, because of the known limits above.
* Bad, because a new test directory, or a judge file elsewhere, must be added to the regex by hand; no check notices one
  that is missing.

### Confirmation

`internal/release/mergify_test.go`: `TestMergify_exceptionPaths` matches a file in each of the eight directories and
the oracle file, and does not match look-alike names or the migration tool; `TestMergify_exceptionRegexIsTheSameInBothQueues` keeps the two queues'
text identical.

## Pros and Cons of the Options

### Leave the end-to-end tests off the list

* Good, because these pull requests queue without waiting.
* Bad, because the agent whose change is judged can change the judge without the lead's approval. <!-- adrlint:allow vocabulary -->

### Add their directories and files to the exception paths

* Good, because the stop is mechanical and resets on every push.
* Bad, because the list must be kept in step with the test directories and files.

## More Information

* Extends [ADR 0182](0182-pull-requests-on-exception-paths-need-the-lead-approved-label-to-queue.md); that file is not <!-- adrlint:allow vocabulary -->
  changed.
* `.mergify.yml`, `docs/branch-protection.md`.
