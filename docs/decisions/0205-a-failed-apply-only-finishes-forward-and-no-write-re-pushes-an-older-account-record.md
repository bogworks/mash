---
status: accepted
date: 2026-11-30
decision-makers: Randy Bias (mash maintainer); contract mash-messaging-policy r8, REQ-011, decision OP-30, issue #1998
---

# A failed apply only finishes forward; no write re-pushes an older account record

## Context and Problem Statement

ADR 0100 rolled a split cluster back by pushing the previous generation's account JWT, and ADR 0114 made that rollback
safe by re-signing the previous JWT on request with every key the run revoked (`Signer.SignPrevious`). A rollback is
still a write that pushes an older account record. Contract r8 REQ-011 (decision OP-30) says no write re-pushes an
older account record. Issue #1998 asks for the rollback path to be removed. What does a failed apply do instead?

## Decision Drivers

* No write re-pushes an older account record (REQ-011).
* A revocation is never lowered or removed (ADR 0114), which a forward-only path keeps by construction.
* The engine stays switched off (ADR 0129); this change is internal to `internal/policyapply` and
  `internal/policyserve`.

## Considered Options

* A failed apply only finishes forward: the target is pushed again and the generation stays pending (chosen).
* Keep the rollback but forbid it after a revocation.
* Keep the rollback as it was.

## Decision Outcome

Chosen option: "Only finish forward".

* `Converge` and the rollback inside it are removed. What remains is a forward finish: gate; if every server already
  holds the target (or the state is applied) stop; otherwise check the fence (`FencePush`), push the target JWT again
  to every server, gate again and return that status. An older JWT is never pushed.
* After a failed or not-applied run the generation always stays pending with the target JWT. Only a resubmission of
  the same content, which pushes and gates again, resolves it. The pending record is cleared only when the generation
  commits.
* `Signer.SignPrevious`, `SignerFuncs.SignPreviousFn`, `PreviousClaims`, `RollbackLedger` and `CommitRollback`
  (`MemLedger`, `KVLedger`), the rollback verification, the `FenceRollback` label, the `rollback` failure check and
  `GateInput.PreviousJWT` are removed, and so is `policyserve.Issuer.SignPrevious`. The keep-revocations checks on the
  target stay: every later JWT keeps every revocation in force.
* The previous generation stays in `GateInput.Previous` only so the status can say which generation a server enforces.

This supersedes the rollback rules of ADR 0114. What no longer applies: the rollback JWT signed on request with every
revoked key, its verification before the push, the rollback failure that left the cluster split, and "pending only
when not every server is back on the previous generation". What still applies: the keys `AfterPush` revokes are merged
into the old-key inventory and the gate's revoked keys, the gate reads the target by content after a revocation, and a
sender that has not connected leaves the generation pending. It also ends the rollback of ADR 0100 and ADR 0119's
"rolled back by Converge".

### Consequences

* Good, because no code path re-pushes an older account record, so none can un-revoke a key.
* Good, because the recovery rule is one sentence.
* Bad, because a server that keeps refusing the push stays on its old generation, partial, until it accepts the
  target; the cluster is not put back on one generation by an older record.

### Confirmation

Unit tests in `internal/policyapply`: a server that drops the first push gets the target on the re-push in the same
run; a server that refuses every push leaves the status partial and the generation pending with the target JWT, and
the cluster's push log holds no older JWT; a second run of the same file finishes it. The engine stays switched off
(ADR 0129), so there is no live test of the new path.

## Pros and Cons of the Options

### A failed apply only finishes forward

* Good, because no write pushes an older record, so none can un-revoke a key.
* Bad, because a server that keeps refusing stays partial until it accepts the target.

### Keep the rollback but forbid it after a revocation

* Good, because a clean failure would still return to one generation.
* Bad, because the rule needs a second path that is hard to test and still pushes an older record.

### Keep the rollback as it was

* Good, because it exists and is tested.
* Bad, because it breaks REQ-011: it is a write that re-pushes an older account record.

## More Information

* ADR 0100, ADR 0114 (superseded in part), ADR 0119, ADR 0129.
* Contract mash 0.6.0 security policy r8, REQ-011, OP-30. Issue #1998.
