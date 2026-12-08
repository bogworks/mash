---
status: accepted
date: 2026-12-08
decision-makers: mash maintainer, through contract 0.6.0-security-policy r9.4 (REQ-011)
---

# A removed scoped signer settles the connections made under it, so a resumed apply gives its senders no witness

Amends: ADR-0126

## Context and Problem Statement

[ADR 0126](0126-a-resumed-apply-gives-no-witness-to-a-sender-the-earlier-push-already-settled.md) settles a removed
sender before witnesses are opened only when every key of the sender is revoked on every server. Since
[ADR 0208](0208-policy-permissions-are-one-scoped-key-and-one-literal-template-per-endpoint-and-the-tag-path-is-removed.md),
removing an endpoint drops its scoped signer from the account JWT without revoking its keys. A resumed apply after such a
push finds the sender's keys unrevoked, so the sender keeps a witness that can never close (the connection it would show
was closed by the push, and any connection open now was made after it), and the run stays `partial` for ever. What
should settle a removed sender whose signer was dropped?

## Decision Drivers

* A witness must not be dropped on a guess: it is dropped only on proof read from every server.
* The gate and `internal/policyapply` are unchanged.
* The proof must rest on what the NATS server does, not on an acknowledgement.

## Considered Options

* A removed sender is also settled when every server's account JWT holds no scoped signer for it (chosen).
* Settle by revocation only (ADR 0126).
* Revoke the keys of a removed endpoint when the signer is dropped.

## Decision Outcome

Chosen option: the first. A removed sender is settled when its keys are revoked on every server (ADR 0126), or when the
account JWT of every server of the declared count, read as in ADR 0126, holds no scoped signer for the sender's key. The
conditions on the read are those of ADR 0126: a short, empty, undecodable or unreadable answer settles nothing.

**Why it is sound.** When a server applies an account JWT whose signing keys changed, it closes every connection whose
user was issued under a signing key that is no longer in the account, with an authentication violation
(nats-server v2.15.3, `server/accounts.go`, `updateAccountClaimsWithRefresh`, lines 4064 to 4080: for each client with a
signing key, `closeConnection(AuthenticationViolation)` when the key is altered or `hasIssuer` is false). A server that
holds a JWT without the signer therefore holds no connection made under it, and none can be made, since a credential
under that signer no longer verifies. This is the same fact ADR 0097 relies on for a changed template. It is read from
the JWT each server holds, not assumed from the push.

### Consequences

* Good, because a resumed apply after a push that removed an endpoint reaches `applied`.
* Good, because the gate is unchanged and a lagging server still keeps every witness.
* Neutral, because the keys of the removed endpoint stay unrevoked, as ADR 0208 says; the credential cannot connect
  because its signer is gone.

### Confirmation

`TestSettledSendersSignerGone` and `TestSettledWitnesses` in `internal/policyserve`, and a resume test in
`internal/policy/engine`.

## Pros and Cons of the Options

### Settle also when the scoped signer is gone (chosen)

* Good, because it rests on the server's own eviction of the signer's connections.
* Bad, because it reasons about one more field of the JWT.

### Settle by revocation only

* Good, because it is ADR 0126 as written.
* Bad, because a removed endpoint's keys are not revoked (ADR 0208), so the run never settles.

### Revoke the keys when the signer is dropped

* Good, because it would fit ADR 0126 unchanged.
* Bad, because it changes ADR 0208, which drops the signer without revoking.

## More Information

Amends [ADR 0126](0126-a-resumed-apply-gives-no-witness-to-a-sender-the-earlier-push-already-settled.md); relies on
[ADR 0097](0097-a-template-change-on-a-scoped-signing-key-closes-open-connections-and-binds-the-reconnect.md) and
[ADR 0208](0208-policy-permissions-are-one-scoped-key-and-one-literal-template-per-endpoint-and-the-tag-path-is-removed.md).
