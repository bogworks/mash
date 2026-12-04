---
status: accepted
date: 2026-12-04
decision-makers: mash lead, on the codex review of #2226
---

# A newer stored copy settles a tie of applied account records only if it keeps their revocations

Amends: ADR-0207

## Context and Problem Statement

[ADR 0207](0207-the-base-of-a-write-skips-a-stored-account-record-that-fails-the-local-check.md)
says two different account records with the same newest iat are refused as ambiguous. Servers can apply different
records at the same iat, and a verified stored copy that is newer than both can settle which record a write builds on.
That stored copy may have been derived from only one of the tied records. If the other tied record, or an older
applied record, revokes a key, the stored copy lacks that revocation, and a write built on it restores the key's access.

## Decision Drivers

* A revocation is never lost ([ADR 0114](0114-a-rollback-never-un-revokes-a-key-and-a-rotated-senders-revoked-keys-join-the-old-key-inventory.md)).
* A repair write should not be blocked when a verified newer record exists.

## Considered Options

* Refuse every tie of applied records at the newest iat (ADR 0207 as written).
* Let any newer verified stored copy settle the tie.
* Let a newer verified stored copy settle the tie only when it keeps every revocation of every record a server applies.

## Decision Outcome

Chosen option: the last. Equal-iat applied records are refused only if no verified stored copy is newer than them. A
newer stored copy settles the tie only when it keeps every revocation of every record a server applies, tied or older: each revoked key is in
the copy, with a time no earlier than in that record. Otherwise the write is refused, with an error that names the
first missing key (keys sorted, so the message is stable) and says that the stored record does not keep a revocation a
server applies.

ADR 0207 is otherwise unchanged; this record changes it for a tie of applied records only.

### Confirmation

`TestLookupBaseNewerStoredCopyKeepsTiedRevocations` and
`TestLookupBaseAppliedTieSettledOnlyAtTheOverallNewest` in `internal/apply`.

### Consequences

* Good, because a write never restores access that a server's applied record revoked.
* Good, because a tie is still settled by a newer record that keeps the revocations.
* Bad, because a newer stored copy that dropped a revocation blocks writes until the servers are repaired.

## Pros and Cons of the Options

### Refuse every tie

* Good, because it is the plainest reading of ADR 0207.
* Bad, because a verified newer record cannot repair the tie.

### Any newer stored copy settles the tie

* Good, because a repair write is never blocked.
* Bad, because it can lose a revocation held by one applied record.

### A newer stored copy that keeps the revocations settles the tie

* Good, because it keeps ADR 0114 and still allows the repair.
* Bad, because it needs a revocation check against every applied record.

## More Information

* `internal/apply/base.go`, `lookupBase` and `missingRevocation`.
