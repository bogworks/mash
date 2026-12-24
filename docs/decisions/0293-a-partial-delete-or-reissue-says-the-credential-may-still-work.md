---
status: accepted
date: 2026-12-24
decision-makers: mash lead, in the review of #3055
---

# A partial delete or reissue says the credential may still work

Amends: ADR-0249

## Context and Problem Statement

Under a policy, `mashctl endpoint delete` and `mashctl endpoint reissue` revoke a key in one account write, proved on every server.
When some servers are not proved, the command exits 1. Its headline said that the credential still works there
([ADR 0249](0249-reissue-under-a-policy-signs-with-the-scoped-key-and-revokes-the-old-user-key-in-one-push.md), and REQ-010 of
the 0.6.0 security policy contract for the delete).

The command does not know that. A server that is not proved may have missed the write, or may have applied it and not answered in
time.

## Decision Drivers

* The output says nothing the command does not know.
* The person learns what an unproved server means for them.

## Considered Options

* "still works", as before.
* "not confirmed", as #3055 merged it; it was never released.
* "may still work" (chosen).

## Decision Outcome

Chosen option: "may still work". It is true in both cases and names the risk. `endpoint renew` already says it so.

* Delete: `deleted on 1 of 2 servers; its credential may still work on tls://nats2:4222`.
* Reissue: `old key revoked on 1 of 2 servers; it may still work on the others`.
* With earlier keys in the same write: `its key and an earlier one may still work on 1 of 2 servers`, and `old key and an earlier
  one` for a reissue.

The rows below the headline still say what each server did or answered. The exit code, the hint and the rerun do not change.

### Consequences

* Good, because the headline is true for a server that missed the write and for one that did not answer.
* Bad, because the reissue's headline now takes two lines of 80 columns with most addresses.

### Confirmation

`TestDeleteUnderPolicyPartialWrite`, `TestDeleteUnderPolicyFailureWithAnEarlierKey`,
`TestReissueUnderPolicyPartialWriteKeepsTheMarkerAndTheStagedKey`, `TestReissueUnderPolicyPartialWriteFoldsAt80Columns`.

## Pros and Cons of the Options

### "still works"

* Good, because it names the risk.
* Bad, because it is wrong for a server that applied the write and did not answer.

### "not confirmed"

* Good, because it is true.
* Bad, because it does not say that somebody may still use the credential.

### "may still work"

* Good, because it is true and names the risk.

## More Information

The Codex review of #3055 found that "not confirmed" departs from ADR 0249 and from REQ-010 and AT-020 of the contract. The
contract says "may still work" from revision 9.6.
