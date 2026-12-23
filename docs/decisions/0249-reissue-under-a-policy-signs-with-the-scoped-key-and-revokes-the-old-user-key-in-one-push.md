---
status: accepted
date: 2026-12-10
decision-makers: Randy Bias (mash maintainer), calls recorded in mash mail #477
---

# Reissue under a policy signs with the scoped key and revokes the old user key in one push

## Context and Problem Statement

REQ-010 of the 0.6.0 security policy contract makes `mashctl endpoint reissue` under a policy sign the new user credential with the
endpoint's scoped key and revoke the old user key. The revocation is an account write, so REQ-011 (proved on every server) and
REQ-014 (built from the record the servers agree on, compared before the push) apply to it. Today reissue under a policy is refused
(ADR 0247), and the revocation helper it would use has known gaps: it builds from the newest record, does not compare before the
push, and leaves the policy record in the ledger stale.

## Decision Drivers

* The new credential is signed by the scoped key, so it carries the generation in force and the policy binds it (#2524).
* The revocation is one record built from the agreed account, compared, size-checked and proved on every server.
* The policy record in force in the ledger matches the servers afterwards.
* A reissue killed at any point finishes on a rerun, with no pending state of its own (ADR 0247).
* Policy code stays behind the `policy` tag and is not linked into released binaries (ADR 0231).

## Considered Options

* One operator-signed push that adds only the revocation, run under the engine's ledger lock (chosen).
* Today's revocation helper, with the scoped key only for signing.
* Sign with the scoped key and leave the old user key unrevoked.

## Decision Outcome

Chosen option: the first.

* `Issuer.RevokeUser` takes the record the servers agree on and adds the revocation of the old user key. Nothing else changes: the
  scoped key stays, no template changes, no other revocation is touched. It refuses an account that does not carry the endpoint's
  scoped key, or carries it under another role or with no scope. Another tool's key is carried unchanged, whatever its role (ADR 0204).
* The record written becomes the one in force, so the reissue refuses, as create and delete do, a record from which another tool
  removed or changed an endpoint's scoped key, or removed a revocation mash made. It names what is missing and pushes nothing.
* The push is compared, size-checked, written to every server and proved on every server, as for create and delete. The record in
  force is then replaced at the same generation, with the same list set and policy file and the pushed token as its JWT.
* The engine takes the ledger lock and runs the reissue inside it. It refuses an endpoint that is not in the list set in force, or
  that has no scoped key, before anything is signed or pushed (a marker or staged key this run made is removed).
* A rerun finds the account the servers agree on as its state: when the old key is already revoked at a time at or after the reissue's own, nothing is pushed,
  the servers are proved again and the reissue goes on. An older revocation (every migrated key carries one, timed before its
  credential) is raised to the reissue's time and pushed: a revocation covers only credentials issued up to its time, and it is never
  lowered. A rerun after a proved push has a later time, so it pushes the raised revocation again: the same key entry, no growth. A
  rerun that finds the record in force differing from the agreed record replaces it, as delete does. There is no new pending slot. A rerun after a push that reached only some
  servers stops with "the servers disagree" until they agree, the known limit of ADR 0247.
* Without the operator key the reissue stops before a marker is written or a key is staged. `--dry-run` needs no key. Without a
  policy, reissue is unchanged.
* Success reads `reissued NAME on S of S servers; its old key no longer works`; a partial write exits 1 and names the servers where
  the old key still works. A failure before the push (a refusal, servers that disagree, a size or local check) pushed nothing and
  removes the marker or staged key; a failure after the push began, or of the ledger update after a proved push, keeps them, and a
  rerun finishes it.

### Consequences

* Good, because the new credential is bound by the policy and the old one stops working on every server, proved.
* Good, because the ledger matches the servers afterwards.
* Bad, because every reissue adds a revocation to the account record, which counts against its size.
* Bad, because a rerun after a partial push stops with "the servers disagree" until they agree (ADR 0247).

### Confirmation

Tests in `internal/policyserve` (one revocation added, nothing else changed), `internal/policyapply` (compare refuses a co-tenant
write, partial writes, a rerun proves every server), `internal/policy/engine` and `cmd/mashctl`. The live test
`TestE2EReissueUnderPolicy` covers the last sentence of AT-018 and AT-012. The release gate's unlinked-packages check confirms that
no released binary links the policy code. The revocation helper used without a policy keeps its known gaps; they are not changed here.

## Pros and Cons of the Options

### Today's revocation helper with the scoped key for signing

* Good, because it changes the least code.
* Bad, because the push is not compared or proved, and the ledger record in force goes stale.

### Sign with the scoped key and leave the old key unrevoked

* Good, because no account write is needed.
* Bad, because the old credential keeps working, which REQ-010 forbids.

## More Information

`contracts/0.6.0-security-policy.md`, REQ-010, REQ-011, REQ-014, AT-012 and AT-018. ADR 0247 for create, ADR 0248 for delete.
