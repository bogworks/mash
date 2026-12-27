---
status: accepted
date: 2026-12-27
decision-makers: the mash maintainers
---

# Two statements of ADR 0297 about a pending file are corrected

Amends: ADR-0297

## Context and Problem Statement

Two statements of [ADR 0297](0297-an-output-is-locked-and-a-pending-file-is-removed-only-when-the-output-holds-its-key.md)
do not match the code ([#3191](https://github.com/bogworks/mash/issues/3191)). An accepted record is not edited, so the
correction needs a record of its own.

## Decision Drivers

* A record says what the code does with a file that may hold the only copy of a seed.
* An accepted record stays as it was accepted.

## Considered Options

* A. Record what holds, and keep the code.
* B. Change the code to match the two statements.

## Decision Outcome

Chosen: A. What holds:

* Rule 2 of ADR 0297 lists four places where a refused run removes its `.pending` file after it recorded, sent or
  revoked something. There is one more: a `reissue --public-key` under a policy whose account write pushed nothing
  removes the marker that it made, although it may have written the issue record of the new key by then.
* ADR 0297 says there is no hint with an issue record that is full past what `mashctl init` raises. That holds only for a
  key that the account revokes, with one exception: a `--public-key` run beside its own rotation marker, whose supplied
  key is refused with such a record, has a hint that moves the marker aside and then makes a new key with
  `mash key create`.
* A key that the account does not revoke has a hint with such a record. For a staged key it moves the file aside; a
  `create` that cannot read the endpoint's record names itself instead. For a `--public-key` key it makes another key with
  `mash key create`, or for a `create` of an endpoint that has that key already it is the `reissue`.

### Consequences

* Good, because the records match the code.
* Bad, because a reader of ADR 0297 has to follow the amendment to find the two corrections.

### Confirmation

Review of the code in `cmd/mashctl`.

## Pros and Cons of the Options

### B. Change the code

* Good, because ADR 0297 would then be right as written.
* Bad, because it changes what a run does with a file only to fit a sentence.

## More Information

Issue #3191.
