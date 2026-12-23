---
status: accepted
date: 2026-12-23
decision-makers: mash lead, on issue #2697
---

# A revocation carries every revocation the other copies of the account record hold into the record it signs

Amends: ADR-0229

## Context and Problem Statement

A revocation is signed from one copy of the account record, the newest one. A revocation held only in another copy, an
older one, or one signed by a key that is not an accepted issuer, was not in the new record. The push replaced that
copy and the key got its access back. [ADR 0229](0229-a-newer-stored-copy-settles-a-tie-of-applied-account-records-only-if-it-keeps-their-revocations.md)
compares revocations only when applied records tie at the newest time.

## Decision Drivers

* A revocation is never lost ([ADR 0114](0114-a-rollback-never-un-revokes-a-key-and-a-rotated-senders-revoked-keys-join-the-old-key-inventory.md)).
* Carrying a revocation only takes access away.

## Considered Options

* Warn, as before.
* Refuse to write while another copy holds a revocation the newest lacks.
* Carry every revocation into the newly signed record.

## Decision Outcome

Chosen option: carry. Every copy the lookup reads, applied or stored, gives the new record its revocations, each at
the latest time any of them has. From a stored copy that an unaccepted key signed, and that is for this account, only
the revocations are taken: nothing else in it is read into the record. A copy that does not decode with a valid
signature, or is for another account, gives nothing.

The refusals stay: a copy that revokes a key later than the time the call was given for it, and tied applied records
(ADR 0229).

### Confirmation

`TestRevokeUsersCarriesRevocationsOfOtherCopies` in `internal/apply`.

### Consequences

* Good, because the next revocation no longer restores a key's access.
* Bad, because a revocation someone removed on purpose comes back while any server still holds the record that has it.
* Bad, because an account-wide revocation in such a copy is carried too, and users issued before its time are refused.
* Bad, because the carried entries count against the size limit of the account record.

## Pros and Cons of the Options

### Warn

* Good, because nothing comes back that someone removed.
* Bad, because a key gets its access back.

### Refuse

* Good, because a person decides.
* Bad, because no command could revoke a key until the servers agree.

### Carry

* Good, because it keeps ADR 0114 with no new step for the person.
* Bad, because of the consequences above.

## More Information

* Issue #2697. `internal/apply/base.go`, `CarryRevocations`; `internal/apply/revoke.go`.
