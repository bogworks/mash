---
status: accepted
date: 2026-12-10
decision-makers: Randy Bias (mash maintainer), calls recorded in mash mail #469
---

# Delete under a policy removes the key and template and revokes the user key in one push

## Context and Problem Statement

REQ-010 of the 0.6.0 security policy contract makes `mashctl endpoint delete` under a policy remove the endpoint's scoped key and
template from the account on every server, so that its credential stops working at once and its connection closes. Today's delete
revokes the user key in a push of its own, built from the newest account record it can find, and does not touch the policy record in
the ledger. Under a policy that leaves the ledger's record in force stale (every later comparison fails), leaves the endpoint's
template in force, and lets a policy apply that runs between the push and the removal of the directory record write the key back.

## Decision Drivers

* The key, its template and the revocation go in one record, built from the account the servers agree on and compared before the
  push (REQ-014), and proved on every server (REQ-011).
* A policy apply must not be able to bring the key back between the proof and the removal of the directory record.
* A delete killed at any point finishes on a rerun, with no pending state of its own (ADR 0247).
* Delete changes no other endpoint's template.
* Policy code stays behind the `policy` tag and is not linked into released binaries (ADR 0231).

## Considered Options

* One operator-signed push that removes the key and template and adds the revocation, with the engine's lock held through the
  directory purge (chosen).
* Keep today's revocation push, and remove the key and template in a second push.
* Fix the revocation helper used by delete, and use it for both.

## Decision Outcome

Chosen option: the first.

* `Issuer.RemoveEndpoint` takes the record the servers agree on, removes the endpoint's scoped key (the key whose role is the
  endpoint and which the key store holds), adds the revocation of its user key (raising a revocation time, never lowering it), and
  signs one record. A foreign scoped key, whatever its role, is carried unchanged (ADR 0204). It refuses when the account
  holds the endpoint's key under another role or with no scope, as the key would stay trusted.
* As for create, delete refuses when the record the servers hold has lost a scoped key or a revocation mash put there,
  since the record it writes becomes the one in force. The endpoint's own key may be missing once its user key is
  revoked: an earlier run removed it.
* The push is compared, size-checked, written to every server and proved on every server, as for create. The record in force is
  then replaced at the same generation with the list set minus the endpoint, and the policy file in force is kept.
* The delete takes the ledger lock once, as every delete does (ADR 0265), here on the engine that writes the account, and
  holds it until the directory record is gone. The engine does not take it again; it refuses when the lock is not held, and
  checks it again before the push. The guarded removal runs inside the engine's write function: the pending marker, the push,
  the purge of the directory record and the address burn all happen under the lock. This inverts create's shape (create calls
  back after the push).
* The account is read, written and proved under the key directory lock (ADR 0265), as create does it. The lock order is the
  same as create's: ledger, then the address's name lock, then the key directory lock.
* While a generation is pending, delete is refused and changes nothing, whether or not that generation names the endpoint.
* A delete that cancels an earlier key of the endpoint first reads the policy again under the lock, and stops if the
  generation moved or one is pending. That cancellation is the ordinary revocation, not part of the delete's own write.
* A rerun finds the account the servers agree on as its state. If the key is gone and the user key is revoked (at any time), the
  push is done: the servers are proved again, the record in force is replaced if it still lists the endpoint, and the removal goes on.
  There is no new pending slot. A rerun after a push that reached only some servers stops with "the servers disagree" until they
  agree, the known limit of ADR 0247.
* Without the operator key the delete stops before anything is touched, with the same message as create. `--dry-run` needs no key.
  Without a policy, or in hosted mode, delete is unchanged.
* The endpoint's scoped seed stays in the key store after a delete. It is the proof that a half-finished write was made by mash. Once
  the key is deleted the account no longer trusts that seed, so it signs nothing the account accepts, and `mashctl doctor` does not
  count a kept seed of a deleted endpoint as a problem.
* The line "it was connected; the servers closed its connection" of the contract's example is not printed: mashctl has no source for
  whether the endpoint was connected.

### Consequences

* Good, because the key, its template and the revocation cannot be separated by a crash, and the ledger matches the servers afterwards.
* Good, because a policy apply cannot bring the key back before the directory record is gone.
* Bad, because the removal now holds the ledger lock while it waits for the address's name lock (up to 20 seconds).
* Bad, because a rerun after a push that reached only some servers stops with "the servers disagree" until they agree (ADR 0247).

### Confirmation

Tests in `internal/listset` (`EndpointLeave`: no other template changes), `internal/policyserve` (one key removed and one revocation
added, every other key unchanged, foreign keys and other owners untouched), `internal/policyapply` (compare refuses a co-tenant write,
partial writes, a rerun proves every server), `internal/policy/engine` (the callback runs under the caller's lock, the
key directory lock across the write, reruns) and `cmd/mashctl`.
The live test `TestE2EDeleteUnderPolicy` covers AT-020. The release gate's unlinked-packages check confirms that no released binary
links the policy code.

The revocation helper that delete uses without a policy keeps its known gaps (no compare before the push, a rebuild on the newest
record); they are not changed here.

## Pros and Cons of the Options

### Keep today's revocation push, and remove the key in a second push

* Good, because the existing helper stays as it is.
* Bad, because the two pushes are separate: a crash between them leaves a revoked user whose key still signs, and the second push
  needs the record the first one made.

### Fix the revocation helper and use it for both

* Good, because every caller gets the compare and the proof.
* Bad, because the helper is used by apply and probe cleanup as well, which makes it a wider change than REQ-010 asks for.

## More Information

`contracts/0.6.0-security-policy.md`, REQ-010, REQ-011, REQ-014, AT-003, AT-012, AT-015 and AT-020. ADR 0247 for create.
