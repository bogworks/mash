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
  removes its marker, although the issue record of the new key is written.
* ADR 0297 says there is no hint with an issue record that is full past what `mashctl init` raises. That holds only for a
  key that the account revokes. A staged key that it does not revoke has a hint that moves the file aside.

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
