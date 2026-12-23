---
status: accepted
date: 2026-12-23
decision-makers: mash lead, on issue #2805
---

# A policy write carries the revocations of the other copies of the account record too

Amends: ADR-0264

## Context and Problem Statement

A policy write (apply, endpoint add, revoke) signs a new account record that replaces every stored copy.
[ADR 0264](0264-apply-requires-only-the-revocations-of-the-user-keys-mash-issued.md) says that what mash does not manage
is neither checked nor put back. A revocation held only in another copy was therefore lost by the write, and the key got
its access back.

## Decision Drivers

* A revocation is never lost ([ADR 0114](0114-a-rollback-never-un-revokes-a-key-and-a-rotated-senders-revoked-keys-join-the-old-key-inventory.md)).
* One rule for every write of the account record ([ADR 0282](0282-a-revocation-carries-every-revocation-of-the-other-copies-of-the-account-record.md)).

## Considered Options

* Carry them, by the rule of ADR 0282 (chosen).
* Leave them, as ADR 0264 reads.

## Decision Outcome

Chosen option: carry. A policy write reads the account record as a revocation does and puts every revocation of every
copy into the record it signs. A read that not every server answered stops the write. What apply requires stays as in
ADR 0264: the revocations of mash's own keys.

### Confirmation

`TestWritesCarryRevocationsOfAWrongKeyCopy` and `TestWritesRefuseAShortStoredRead` in `internal/policyserve`.

### Consequences

* Good, because a write no longer restores a key's access.
* Bad, because a revocation another tenant removed comes back while a server still holds an older copy.
* Bad, because a policy write needs every server to answer the lookup.
* A revocation that reaches a stored copy after the write read it, and before its push, is still replaced (#2903).

### Cost

A policy write reads every stored copy once more, over the full window. On the machine of the person running it,
each write takes about 7 seconds longer (the 2 second read of what servers apply and the 5 second read of what they
store). A create measured at 6.5 to 10.3 seconds (ADR 0247) becomes about 14 to 17. AT-003 of the policy contract
records the time of a create and sets no limit. Running the two full reads at the same time would win some of it back
and is left to a later change.

## Pros and Cons of the Options

### Carry

* Good, because every write of the account record follows one rule.
* Bad, because a revocation removed on purpose can come back.

### Leave them

* Good, because mash puts nothing back that it does not manage.
* Bad, because a key gets its access back through a policy write.

## More Information

Issue #2805.
