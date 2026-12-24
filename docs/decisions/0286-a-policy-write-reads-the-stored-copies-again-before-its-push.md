---
status: accepted
date: 2026-12-24
decision-makers: mash lead, on issues #2839 and #2903
---

# A policy write reads the stored copies again before its push, and proves every server that answered it

Completes: ADR-0283

## Context and Problem Statement

[ADR 0283](0283-policy-writes-carry-the-revocations-of-the-other-copies-too.md) left two gaps in a policy write:

* A revocation that reached a stored copy after the write read it, and before the push, was replaced (#2903). An endpoint
  delete and a reissue did not carry the revocations of the other copies at all.
* The push stopped collecting answers once every listed server had answered. A server that joined in between took the
  push unseen, and a server with the name of a listed one was taken for it (#2839).

## Decision Drivers

* A revocation is never lost ([ADR 0114](0114-a-rollback-never-un-revokes-a-key-and-a-rotated-senders-revoked-keys-join-the-old-key-inventory.md)).
* A write is reported as done only when every server that took it is proved.
* A policy write gets at most about 5 seconds slower, and a revoke or delete without policy does not get slower.

## Considered Options

* Read every stored copy again before each push (chosen).
* Compare only the record the servers apply, as before.

## Decision Outcome

Chosen option: read again. Each of the policy pushes (the write of a create, delete or reissue; the revoke; the apply and
its second push of the same record) first reads what the servers apply and every stored copy. A push that would lose a
revocation, or set it to an earlier time, is not made:

* A create, delete or reissue builds its record once more, with that revocation, and refuses the second time.
* An apply and a revoke refuse and say to run again. The next run carries the revocation.
* An apply does not push its record a second time. It ends partial and names the key.

The two reads run at the same time.

A policy push collects answers for one second after every listed server has answered. Servers are told apart by their ID.
A server that answered and was not listed must be proved too, and a server set that is not complete proves nothing.

### Confirmation

`TestWritesKeepARevocationThatCameAfterTheFirstRead`, `TestRunPushesNothingThatLosesARevocation`,
`TestWriteAccountProofNeedsTheWholeServerSet`, `TestUnlistedServersAreToldApartByID` and `TestPushCollectsALateAnswer`.

### Consequences

* Good, because a revocation is lost only when it arrives between the second read and the push. NATS has no push that
  checks the record it replaces, so that moment stays.
* Good, because a delete and a reissue keep the revocations of the other copies as well.
* Bad, because a delete and a reissue need every server to answer the lookup.
* A server that joins and answers more than one second after the listed ones is not seen.

### Cost

Medians of 4 to 10 runs of `mashctl` against one server:

| Command | Before | After | Change |
|---|---|---|---|
| Create an endpoint | 13.8 s | 14.0 s | +0.1 s |
| Delete an endpoint | 6.8 s | 11.1 s | +4.3 s |
| Reissue an endpoint | 14.1 s | 18.5 s | +4.5 s |
| Apply a policy that adds a rule | 25.5 s | 25.6 s | +0.1 s |
| Apply a policy that removes a rule | 37.4 s | 37.6 s | +0.2 s |

A delete and a reissue read the stored copies for 5 seconds where they did not before. A create and an apply already
read them; the two reads now run at the same time, which pays for the second one.

## Pros and Cons of the Options

### Read every stored copy again

* Good, because the copy that changed is found before it is replaced.
* Bad, because the read takes 5 seconds: a server that holds a copy may answer late, so it always waits that long.

### Compare only the record the servers apply

* Good, because it is faster.
* Bad, because a server that has not loaded the account shows its stored copy only to the lookup.

## More Information

Issues #2839 and #2903.
