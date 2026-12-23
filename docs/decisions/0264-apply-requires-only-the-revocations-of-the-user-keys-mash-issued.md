---
status: accepted
date: 2026-12-22
decision-makers: mash lead
---

# Apply requires only the revocations of the user keys mash issued

Amends: ADR-0234

## Context and Problem Statement

`mashctl policy apply` refused unless the account record kept every revocation of the committed record, of the pending
attempt and of each server. The NATS account is shared: another tenant removing its own revocation then stopped every
apply. [ADR 0247](0247-create-under-a-policy-keeps-the-policy-file-in-the-ledger-and-rewrites-the-record-in-force-at-the-same-generation.md)
already limits create to the revocations of the user keys in the issue record. Which revocations does apply require?

## Decision Drivers

* mash is one tenant of the NATS account: what it does not manage is neither checked nor put back.
* A revocation of mash's own is never dropped or dated earlier.
* One rule for create, apply, finish, the re-proof of an unchanged apply and `policy show`.

## Considered Options

* The revocations of the user keys in the issue record, as create does (chosen).
* Every revocation, as before.

## Decision Outcome

Chosen option: the first. `policyapply.OwnKeys` is the rule.

* Before a push, the account JWT keeps each revocation of mash's that the committed record, the pending attempt or a
  server holds, at a time no earlier, and revokes each key the issue record says is revoked.
* A server is on the committed generation (ADR 0234) when it keeps mash's committed revocations. Every other claim
  must still be equal.
* An issue record that cannot be read refuses the command. Nothing is pushed. Apply and finish read it before they
  mint the witness credentials, so that there are none to revoke either, and again under the locks.
* The rule does not change which record a push is built on. Apply still refuses while the servers hold differing
  account records, also when only another tenant's revocation differs: it never picks one and never merges them. The
  exception of a pending generation (servers on the committed or the pending record) is unchanged. An unchanged apply
  pushes nothing and judges each server on its own.

### Consequences

* Good, because another tenant's change to its own revocations, once every server holds it, does not stop an apply.
* Bad, because apply still refuses while only some servers hold that change.
* Bad, because a revocation of a user key that the issue record does not hold, made by hand for one of mash's
  endpoints, is no longer required.
* Bad, because an account-wide revocation (`*`) is not in the issue record either, so apply does not notice when
  someone removes it, although it also covers mash's keys.
* An issue record that does not exist refuses the command, like one that cannot be read.

### Confirmation

`internal/policyapply/apply_revocations_test.go` and `internal/policy/engine/create_record_test.go`.

## Pros and Cons of the Options

### The revocations of the user keys in the issue record

* Good, because another tenant's change to its own revocations, once every server holds it, does not stop an apply.
* Bad, because a revocation made by hand for a user key the issue record does not hold is not required.

### Every revocation

* Good, because no revocation can go missing without apply saying so.
* Bad, because one tenant removing its own revocation stops every apply.

## More Information

* Amends [ADR 0234](0234-a-server-holds-the-committed-generation-when-it-holds-the-committed-account-jwt-or-it-with-revocations-added-since.md).
* The rule create follows is in
  [ADR 0247](0247-create-under-a-policy-keeps-the-policy-file-in-the-ledger-and-rewrites-the-record-in-force-at-the-same-generation.md).
