---
status: accepted
date: 2026-12-09
decision-makers: mash maintainer, through contract 0.6.0-security-policy r9.4 (REQ-011)
---

# A key with a malformed issue time in its history is treated as an incomplete history

Amends: ADR-0235

## Context and Problem Statement

[ADR 0235](0235-a-key-whose-issue-history-cannot-be-shown-complete-is-not-judged-by-revocation-and-does-not-stop-other-senders-settling.md)
gives a key whose issue history cannot be shown complete no issue time, so it is not judged by revocation and does not
stop other senders settling; it says a read error other than an incomplete, capped or absent history fails the read. A
key can also have an old revision whose `issued_at` is missing or not a time (`admin.MalformedIssuedAtError`). mash
never writes such a record (`recordIssued` always fills `issued_at`, `MarkRevoked` copies it); only a hand-made write over
the admin connection can. The bucket cannot delete a revision, so the condition lasts until the key's history reaches
its cap. Read as a failed read, one such key stops every sender settling by revocation, and the apply falls back to
opening a witness for every sender. What does a malformed issue time settle?

## Decision Drivers

* A witness must not be dropped on a time that cannot be trusted: the greatest time over the revisions that do parse is
  not the greatest time over the history.
* One key's permanent condition must not hold every other sender's witness open.
* Settling by a dropped signer needs no issue time.

## Considered Options

* The key is treated as an incomplete history: no issue time, not judged by revocation, others settle (chosen).
* The read fails and nothing settles (ADR 0235 as written).

## Decision Outcome

Chosen option: the first. `AdminIssueRecord.AllHistory` gives a key whose history read returns a
`MalformedIssuedAtError` a zero issue time, as for an incomplete history: settling reads it as "cannot be judged", its
sender is not settled by revocation and still may be settled by a dropped signer ([ADR 0233](0233-a-removed-scoped-signer-settles-the-connections-made-under-it-so-a-resumed-apply-gives-its-senders-no-witness.md)).
Every other read error still fails the read.

### Consequences

* Good, because a record nobody but a hand-made write can produce no longer blocks the settling of every other sender.
* Good, because no witness is dropped on an issue time that may be too early.
* Neutral, because the sender of the malformed key keeps its witness until its signer is dropped or the history reaches
  its cap.

### Confirmation

The malformed-`issued_at` subtest of `TestAdminIssueRecordAllHistory` in `internal/policyapply` (that key gets no issue
time, the other key keeps its time, no error).

## Pros and Cons of the Options

### Treated as an incomplete history

* Good, because one permanent condition has a local effect, as ADR 0235 chose for the capped key.
* Bad, because that key's sender settles only by its signer.

### The read fails

* Good, because it is the literal reading of ADR 0235.
* Bad, because a malformed old revision blocks revocation settling for every sender.

## More Information

Amends [ADR 0235](0235-a-key-whose-issue-history-cannot-be-shown-complete-is-not-judged-by-revocation-and-does-not-stop-other-senders-settling.md).
