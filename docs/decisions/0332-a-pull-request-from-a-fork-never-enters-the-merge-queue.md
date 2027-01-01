---
status: accepted
date: 2027-01-01
decision-makers: mash lead <!-- adrlint:allow vocabulary -->
---

# A pull request from a fork never enters the merge queue

Amends: ADR-0177, ADR-0182, ADR-0223

## Context and Problem Statement

[ADR 0177](0177-a-pull-request-enters-the-queue-by-itself-when-its-checks-and-codex-are-clean.md) lets a pull request enter the queue by itself when its checks and `codex-review` are
clean, and [ADR 0182](0182-pull-requests-on-exception-paths-need-the-lead-approved-label-to-queue.md) asks for a label only on some <!-- adrlint:allow vocabulary -->
paths. Neither looks at where a pull request comes from, so an outside contributor's pull request could merge without a
person having decided to take it. May the queue take a pull request from a fork?

## Decision Drivers

* Whether mash takes an outside contribution is a person's decision, not the result of green checks.
* The contributor keeps the credit for the work.
* A contributor hears from a person, not from a bot's labels and notices.

## Considered Options

* No queue takes a pull request from a fork; an accepted contribution comes in through a branch of this repository.
* A fork's pull request enters once a maintainer puts a label on it.
* Leave it as it is.

## Decision Outcome

Chosen option: no queue takes a pull request from a fork.

* `-from-fork` is a queue condition of every queue and an automatic-merge condition, so neither green checks nor a queue
  command gets a fork's pull request in.
* A maintainer reads the pull request. An accepted contribution comes in through a branch of this repository, with the
  contributor as the author of the commits, and passes the same checks and reviews as any other change.
* The rules that label a pull request or write on it leave a fork's out. A label goes on and off by two rules, because
  Mergify's `toggle` takes a label off whenever its conditions do not match.

Nothing changes for a pull request from a branch of this repository.

### Consequences

* Good, because outside code reaches `main` only after a person has decided to take it.
* Bad, because a maintainer makes that branch by hand, and the contributor's own pull request is closed, not merged.
* Neutral, because Mergify's checks still show on a fork's pull request.

### Confirmation

`TestMergify_forksWaitForAPerson` in `internal/release/mergify_test.go` fails when a queue, the automatic merge or a
label or comment rule lacks the condition, and when a rule uses `toggle`.

## Pros and Cons of the Options

### A label from a maintainer

* Good, because the contributor's own pull request merges.
* Bad, because a fork's workflow token is read-only, so the label could not be taken off when the contributor pushes again
  ([ADR 0223](0223-label-reset-and-adr-lint-run-on-pull-request-not-pull-request-target.md)).

### Leave it as it is

* Good, because nothing has to be done by hand.
* Bad, because green checks alone would decide.

## More Information

* ADR 0223 named two ways for a maintainer to handle a fork's pull request: land it through a branch of this repository,
  or remove its labels and run the job again. Only the first one remains.
* `docs/branch-protection.md` lists each queue's conditions.
