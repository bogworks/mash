---
status: accepted
date: 2026-12-24
decision-makers: mash lead, on issue #3029
---

# A reissue or delete under a policy puts back the revocations the servers lost

Amends: ADR-0249 and ADR-0288

## Context and Problem Statement

Another writer of the account that worked from an older copy can drop revocations that mash made. The keys then work
again. Under a policy, every write refused such a record unless the write itself revoked the lost keys. Two cases had
no way out. Both were run on a real server (#3029):

* The revocations of keys of two endpoints are lost. Reissue and delete of each endpoint are refused because of the other
  one's key. Create and apply are refused too.
* A delete was stopped after its push and before the policy record was updated, and the revocation of an earlier key
  of that endpoint is lost. The delete run again cancels the earlier key first, in a write that is refused because the
  endpoint's scoped key is missing. The delete cannot be finished.

## Decision Drivers

* mash never removes a revocation ([ADR 0114](0114-a-rollback-never-un-revokes-a-key-and-a-rotated-senders-revoked-keys-join-the-old-key-inventory.md)).
* mash is one tenant of the account: what it does not manage is not put back ([ADR 0264](0264-apply-requires-only-the-revocations-of-the-user-keys-mash-issued.md)).
* The commands that repair one lost revocation repair several, in any order, without a new command.

## Considered Options

* The write puts them back (chosen).
* A command that only repairs the account record.
* Go on refusing, and say which key is missing.

## Decision Outcome

Chosen option: the write puts them back. It applies to a reissue, a delete, and the cancellation of a deleted
endpoint's keys.

* **What.** Every revocation of a key that the issue record names and that the record in force revokes, at the time it
  has there. A key that only the issue record calls revoked gets the time in the issue record; it counts as lost only
  when the account does not revoke it at all, because that time can be later than the account's. No time is lowered,
  and no key that the issue record does not name is put back. One function decides this for all three
  (`policyapply.ReadOwedRevocations`).
* **How.** In the same push as the command's own change, so it is compared, size-checked and proved with it. A record
  that no longer fits is refused before the push.
* **Nothing to do** is the answer only when no copy of the account record, applied or stored, lacks one of them.
* **A reissue that has no key to cancel** makes no account write and repairs nothing: one whose `--public-key` names the
  key in use, or a resumed rotation whose write was already made. A plain reissue always makes a new key, so it writes
  and repairs. The hints name that form.
* **A delete makes one write.** It revokes the endpoint's earlier keys that a server accepts again together with the
  current one. A damaged entry of the issue record does not stop it ([ADR 0269](0269-a-finished-delete-run-again-may-cancel-the-endpoints-keys-again.md));
  that entry's key is put back when the record in force revokes it.
* The command says how many revocations of other keys it put back.
* Create and apply go on refusing, and name a reissue or a delete as the way out.

This replaces these sentences:

* ADR 0249: "so the reissue refuses, as create and delete do, a record from which another tool removed or changed an
  endpoint's scoped key, or removed a revocation mash made. It names what is missing and pushes nothing." The refusal
  stays for a scoped key, and for a create.
* ADR 0288: "A delete cancels the earlier keys first, in a write of their own, then does its own write. If the second one
  fails, the message says that only the earlier keys were cancelled."
* ADR 0288: "The engine refuses to write from a record that lost a revocation mash made. A revocation that this write
  makes again is excepted, unless the record in force dates it later than this write does." It holds for a create only,
  which makes none.
* ADR 0288: "A delete that cancels earlier keys goes on when an entry of the issue record is damaged, but still refuses
  when the servers lost a revocation of that entry's key. A reissue and the delete's own write stop on a damaged entry."
  Only the reissue stops now.
* ADR 0288: "Bad, because a delete with an earlier key to cancel makes two account writes, each read and proved."

### Confirmation

Tests of `ReadOwedRevocations` in `internal/policyapply`, of both writes in `internal/policyserve`, and of the three
commands in `internal/policy/engine` and `cmd/mashctl`. The live test `TestE2ELostRevocationsArePutBack` runs both
cases above on a real server.

### Consequences

* Good, because any one plain reissue or delete repairs every lost revocation. A reissue with no key to cancel does not.
* Good, because a stopped delete can be finished when an earlier key was lost too.
* Bad, because a revocation that someone removed on purpose comes back with the next reissue or delete.
* Bad, because a create or an apply still needs a reissue or a delete first.

## Pros and Cons of the Options

### The write puts them back

* Good, because the records it needs exist, and the order of repairs does not matter.

### A command that only repairs

* Good, because nothing else changes with the repair.
* Bad, because it is one more command to know, for a rare fault.

### Go on refusing

* Good, because the person sees that another tool changed the account.
* Bad, because the keys go on working, and mash has no command that stops them.

## More Information

Issue #3029.
