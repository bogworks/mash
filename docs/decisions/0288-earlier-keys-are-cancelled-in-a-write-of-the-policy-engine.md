---
status: accepted
date: 2026-12-24
decision-makers: mash lead, on issues #2876 and #2880
---

# Under a policy, the earlier keys of an endpoint are cancelled in a write of the policy engine

Amends: ADR-0248 and ADR-0249

## Context and Problem Statement

Another change to the account can undo the revocation of a user key that an endpoint had before. `mashctl endpoint
reissue` and `mashctl endpoint delete` look for such keys and cancel them again. Under a policy they did that with the
ordinary revocation, beside the engine's own write ([ADR 0248](0248-delete-under-a-policy-removes-the-key-and-template-and-revokes-the-user-key-in-one-push.md),
[ADR 0249](0249-reissue-under-a-policy-signs-with-the-scoped-key-and-revokes-the-old-user-key-in-one-push.md)):

* The ordinary revocation pushes an account record that the ledger does not know. The next policy command finds servers
  that hold another record than the one in force (#2876).
* A reissue cancelled them after the new credential was written. When that failed, the reissue was done and an earlier
  key still worked.
* A delete of an endpoint that is deleted already read no generation, so it cancelled its keys while a generation was
  pending, and in a record the policy commands did not know (#2880).

## Decision Drivers

* Under a policy one writer changes the account: under the policy lock, compared before the push, proved on every
  server, with the ledger following.
* The same command finishes a run that failed.
* A revoke or delete without a policy does not get slower.

## Considered Options

* Cancel them in a write of the engine (chosen).
* Keep the ordinary revocation and write the record it pushed to the ledger afterwards.

## Decision Outcome

Chosen option: a write of the engine.

* A reissue revokes the old key and the earlier ones in one write, before the new credential is written. A reissue that
  finishes a stopped one has no old key to revoke, and cancels the earlier ones in a write of their own.
* A delete cancels the earlier keys first, in a write of their own, then does its own write. If the second one fails,
  the message says that only the earlier keys were cancelled.
* A delete of an endpoint that is deleted already reads the generation in force when it has a key to cancel, and needs
  the operator key then. While a generation is pending it is refused and changes nothing.
* The engine refuses to write from a record that lost a revocation mash made. A revocation that this write makes again
  is excepted, unless the record in force dates it later than this write does.
* A delete that cancels earlier keys goes on when an entry of the issue record is damaged
  ([ADR 0269](0269-a-finished-delete-run-again-may-cancel-the-endpoints-keys-again.md)), but still refuses when the servers lost a
  revocation of that entry's key. A reissue and the delete's own write stop on a damaged entry.

Without a policy both commands cancel these keys as before.

### Confirmation

`TestReissueUnderPolicyCancelsALostEarlierKeyInTheSameWrite`,
`TestReissueUnderPolicyWithoutRotationCancelsALostEarlierKey`, `TestDeleteAgainUnderPolicyCancelsThroughTheEngine`,
`TestDeleteAgainWithAPendingGenerationWritesNothing`, `TestReissueWriteAcceptsTheLossItRepairs`,
`TestCancelKeys` and `TestCancelKeysWithADamagedIssueRecord`.

### Consequences

* Good, because the record the servers hold stays the one in the ledger, and the next policy command accepts it.
* Good, because a reissue that fails to cancel an earlier key has written no credential, and can be run again.
* Bad, because a delete with an earlier key to cancel makes two account writes, each read and proved.
* Bad, because cancelling a key of a deleted endpoint under a policy needs the operator key.

## Pros and Cons of the Options

### A write of the engine

* Good, because it has the checks every other policy write has.

### The ordinary revocation, with the ledger written afterwards

* Good, because a deleted endpoint's keys could be cancelled without the operator key.
* Bad, because a run stopped between the two leaves the ledger behind the servers.

## More Information

Issues #2876 and #2880.
