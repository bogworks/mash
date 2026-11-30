---
status: accepted
date: 2026-11-30
decision-makers: mash lead, on the codex review of the write proof (2026-11-30)
---

# The base of a write skips a stored account record that fails the local check

Amends: ADR-0059

## Context and Problem Statement

[ADR 0059](0059-mashctl-checks-who-issued-the-account-jwt-carries-only-its-own-signing-keys-and-requires-tls-for-admin-connections.md)
says an account JWT fetched from the resolver that fails verification is refused. A write starts from a base record: in `internal/apply`
(today `apply` and `revoke`), and in the policy signer, which reads the base of its next signed record with
`apply.CurrentAccountClaims`. Both use one rule (`lookupBase`). Its candidates are the records the servers apply, each of which must
pass the local check or the write is refused, and the stored copies from the claims lookup. A server that has not
loaded the account may hold a stored copy that no server applies and that the resolver kept although it does not pass
the local check. Refusing on that copy blocks every repair write, even when a verified newer record exists.

## Decision Drivers

* A write must build on a record that passes the local check.
* A revocation is never lost ([ADR 0114](0114-a-rollback-never-un-revokes-a-key-and-a-rotated-senders-revoked-keys-join-the-old-key-inventory.md)),
  so the base must be the newest verified record.
* A repair write must not be blocked by a copy that nothing applies.

## Considered Options

* Refuse on any stored copy that fails the local check (ADR 0059 as written).
* Skip a stored copy that fails the local check, and refuse only when nothing else is left to build on.

## Decision Outcome

Chosen option: skip the copy. The base is the record with the newest iat among the records the servers apply and the
stored copies that pass the local check. A stored copy that fails the local check is never a base. It is refused, with
the reason, only when no other candidate is left. A record the servers apply that fails the local check is still
refused. Equal iat with a different jti is refused. The output warns when the base is a stored copy.

ADR 0059 is otherwise unchanged; this record changes it for the choice of base only.

### Confirmation

`TestLookupBaseFromAppliedRecords` and `TestRevokeUsersKeepsRevocationsOfANewerStoredCopy` in `internal/apply`.

### Consequences

* Good, because a repair write goes ahead on the newest verified record and keeps its revocations.
* Good, because a stored copy that fails the local check is never built on.
* Neutral, because a skipped copy is not reported when a verified base exists.

## Pros and Cons of the Options

### Refuse on any failing stored copy

* Good, because it is the plainest reading of ADR 0059.
* Bad, because one copy that nothing applies blocks every write.

### Skip a failing stored copy

* Good, because the base is always a verified record.
* Bad, because a failing copy is quietly passed over while a verified base exists.

## More Information

* `internal/apply/base.go`, `lookupBase` and `CurrentAccountClaims`; `internal/policyserve/signer.go`, `Issuer.current`.
