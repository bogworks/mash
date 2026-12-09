---
status: accepted
date: 2026-12-08
decision-makers: mash maintainer, through contract 0.6.0-security-policy r9.4 (REQ-011)
---

# A key whose issue history cannot be shown complete is not judged by revocation, and does not stop other senders settling

Amends: ADR-0126

## Context and Problem Statement

[ADR 0126](0126-a-resumed-apply-gives-no-witness-to-a-sender-the-earlier-push-already-settled.md) settles a removed
sender by revocation only when each of its keys is revoked on every server at or after its issue time, and says that an
issue history that cannot be shown complete settles nothing. The issue record read before settling held only the latest
revision of each key; the greatest issue time over the key's complete history is needed, because a reissue that keeps the
key can carry an earlier time after a clock rollback. A key's retained history can be capped, or cannot be shown
complete, and that is permanent for that key. Read as "nothing settles at all", one such key would stop every sender
settling, including a sender settled by a dropped signer ([ADR 0233](0233-a-removed-scoped-signer-settles-the-connections-made-under-it-so-a-resumed-apply-gives-its-senders-no-witness.md)),
which does not use issue times. What does an incomplete history settle?

## Decision Drivers

* A witness must not be dropped on a guess: a credential issued later than the time judged would pass a revocation check
  it should fail.
* One key's permanent condition must not hold every other sender's witness open for ever.
* Settling by a dropped signer needs no issue time.

## Considered Options

* The key whose history cannot be shown complete is not judged by revocation; every other key and sender settles as
  usual (chosen).
* Any incomplete history settles nothing for any sender.
* Judge the key by its latest revision's time.

## Decision Outcome

Chosen option: the first. The issue record is read with each key's greatest issue time over its complete history. A key
whose history is incomplete, capped, or absent from the history read, or has a revision whose issued_at is missing or
malformed (#2367), gets no issue time, which settling reads as "cannot
be judged": its sender is not settled by revocation, and still may be settled by a dropped signer (ADR 0233). A read
error other than these fails the read, and nothing settles. This is the same fail-closed reading of ADR 0126 applied to
the one key and its sender, not to the others.

### Consequences

* Good, because a long-lived key with a capped history no longer blocks the settling of every other sender.
* Good, because no witness is dropped on an issue time that may be too early.
* Neutral, because a sender whose only unjudged key is the capped one keeps its witness until its signer is dropped or
  the key is shown complete.

### Confirmation

`TestAdminIssueRecordAllHistory` in `internal/policyapply` (greatest time; an incomplete, capped, absent or malformed-issued_at
history gives no issue time for that key only; another read error fails the read), `TestSettledSendersRevocation` and
`TestSettledSendersSignerGone` in `internal/policyserve`.

## Pros and Cons of the Options

### The key is not judged, others settle

* Good, because one permanent condition has a local effect.
* Bad, because the capped key's sender settles only by its signer.

### Any incomplete history settles nothing

* Good, because it is the literal reading of ADR 0126.
* Bad, because one capped key blocks every sender for ever, including those a dropped signer would settle.

### Judge by the latest revision

* Bad, because after a clock rollback an earlier latest time lets an older credential pass the check.

## More Information

Amends [ADR 0126](0126-a-resumed-apply-gives-no-witness-to-a-sender-the-earlier-push-already-settled.md); sits beside
[ADR 0233](0233-a-removed-scoped-signer-settles-the-connections-made-under-it-so-a-resumed-apply-gives-its-senders-no-witness.md),
which settles by a dropped signer and needs no issue time.
