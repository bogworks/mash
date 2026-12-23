---
status: accepted
date: 2026-12-22
decision-makers: the mash coordinator (mash-lead)
---

# A finished delete, run again, may cancel the endpoint's keys again

Amends: ADR-0088

## Context and Problem Statement

A revocation is written by replacing the whole account JWT, and the servers offer no compare-and-set. When two
administrators change one account at the same moment, the later write can drop the revocation the earlier one made
(issue #199, a stated limit). A deleted endpoint's credential then connects again.

[ADR 0088](0088-a-retired-new-form-name-is-burned-in-a-durable-bucket-by-a-two-phase-marker-that-is-never-deleted.md)
lets the same command finish a retirement that stopped part-way. Once it had finished, a second `endpoint delete` revoked
nothing, and no command did (issue #2657). How does an administrator repair a lost revocation?

## Decision Drivers

* A deleted endpoint must not stay able to connect, and a command must not say it is deleted when nothing was cancelled.
* The repair uses the records mash already keeps.
* The live key of an endpoint is never cancelled by a repair.

## Considered Options

* `endpoint delete ADDRESS` run again revokes the endpoint's keys again where a server lacks the revocation
* A new command that revokes a recorded key
* A lock on the account shared by all administrators

## Decision Outcome

Chosen option: "`endpoint delete ADDRESS` run again", because it is the command an administrator already tries, and the
records it needs exist.

* **Which keys.** Every key the issue record holds as revoked for that address and, when it has a retirement marker, the
  key in it. The key that the directory record names, if there still is one, is not among them: the delete cancels it
  last. A key that the issue record now gives to another address is that endpoint's and is left alone. A key counts as
  cancelled when every server, in its stored and its applied record, revokes it at or after the newest issue time
  recorded for it, in any kept revision. An older entry, which `endpoint renew` leaves, is not enough.
* **Damaged entries.** An entry of the issue record that cannot be read does not stop the repair of the other keys. Both
  commands go on with the entries they can read and print one warning that not every earlier key could be checked.
* **How.** The same check for credentials dated in the future, the same revocation and the same proof on every server as
  the first delete. A server that does not answer is an error, and the command never reports a deletion then.
* **When nothing is missing** the command answers as before. The marker stays final and the address stays burned.
* **Replaced keys.** `endpoint reissue ADDRESS` passes the address's earlier keys that are no longer cancelled to the
  revocation it already makes for the current key. It never passes the current key as an earlier one, nor the new one.
  A reissue that finishes a stopped one has no current key to cancel; it cancels only the earlier keys that need it.
  The earlier keys are read together, before the endpoint's lock is taken: the lock is short, and a read takes seconds.
* **Delete.** It lists the earlier keys once more under the endpoint's lock, and leaves alone a key that another address
  was given meanwhile. A delete that finishes one stopped after its pending marker, with the directory record still
  there, cancels the earlier keys that need it too, then the current key. The first delete of an endpoint does so too,
  and asks the servers for their revocations only when the endpoint has earlier keys.
* **No lock.** One administrator at a time stays the stated limit.

### Consequences

* Good, because running the same command again repairs the fault, with no new verb or record.
* Bad, because a second delete or a reissue asks every server for its revocations.
* Bad, because nothing repairs it unasked: `doctor` sees a lost revocation only while the key is connected.
* Bad, because repairing a replaced key also changes the endpoint's current credential.

### Confirmation

Tests in `cmd/mashctl`: a lost revocation is made again on delete and on reissue; a server that does not answer fails the
command; the current, new and staged keys are never revoked as earlier ones, nor is a key of another endpoint; a damaged
entry of another endpoint hides no lost revocation.

## Pros and Cons of the Options

### A new command that revokes a recorded key

* Good, because it would change nothing else.
* Bad, because it is one more verb for a rare repair, and it works on keys where every other command works on addresses.

### A lock on the account

* Good, because the fault would not arise between two copies of `mashctl`.
* Bad, because it does not bind other tools that write the account, and a lost lock needs its own repair.

## More Information

Issues #2657 and #199. The planner decided on 2026-12-22, in #2657, that `mashctl` gets this repair. Operator view:
`docs/operations.md`, "One administrator at a time". The check of a key's issue times is
[ADR 0115](0115-a-revocation-needs-the-issue-record-to-show-a-keys-whole-history-and-the-bucket-says-so-in-its-stream-metadata.md).
