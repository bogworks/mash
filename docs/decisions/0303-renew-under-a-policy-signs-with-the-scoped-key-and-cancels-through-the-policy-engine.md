---
status: accepted
date: 2026-12-26
decision-makers: the mash maintainers
---

# Renew under a policy signs with the scoped key and cancels through the policy engine

## Context and Problem Statement

`mashctl endpoint renew` ([ADR 0218](0218-a-same-key-re-sign-is-a-standing-mashctl-operation-delivered-to-the-endpoints-inbox.md))
signs a new credential for the key an endpoint already has, mails it to the endpoint, and cancels the old one once the new one
is seen in use. It signs with the account's key and the full permissions of the address. Under a policy an endpoint's credential
is signed by its own scoped key, whose template in the account sets what it may do. A renewed endpoint would get back what the
policy took away. The cancellation also writes the account without the policy engine, so the policy record in force no longer
matches the servers. How does renew work under a policy?

## Decision Drivers

* A renewal never widens what an endpoint may do.
* The policy record in force matches the servers afterwards.
* A renewal stopped at any point is finished by the same command.
* Without a policy, and in the released binaries, nothing changes.

## Considered Options

* A. Sign with the scoped key, and cancel with the engine's account write, as a reissue does.
* B. Sign with the scoped key, and cancel as without a policy.
* C. Refuse renew under a policy.

## Decision Outcome

Chosen option: A.

* renew reads the generation of the policy in force before it signs. When it cannot read it, it refuses: it cannot tell which key
  signs the endpoint. It also refuses while a generation is pending, for an endpoint that is not under the policy or has no
  scoped key, and without the operator key. It never uses the account's key instead.
* The credential is signed under the policy lock. The issue record gets the generation and the scoped key as the issuer.
* The policy lock is released while renew waits to see the new credential in use, because that can take minutes.
* The old credential is cancelled at one second before the new one's issue time, in the engine's account write. The name lock is
  checked as the last step before the push.
* The engine puts back a revocation that the record in force has and the servers lost. One dated at or after the new credential
  would cancel that too, so renew refuses before it signs, and looks again before it cancels.
* A credential that an earlier run sent counts only when the endpoint's scoped key signed it. Otherwise renew signs again.
* With no policy, the policy lock is held while renew signs and while it cancels, so that no policy comes into force in between.
* `--dry-run` needs no operator key, and says what it did not check.

### Consequences

* Good, because the policy binds a renewed credential like any other.
* Good, because the policy record matches the servers after a renewal.
* Bad, because a renewal under a policy needs the operator key, as a reissue does.
* An endpoint takes a new credential only from its account's key or from the key that signed its current one. One whose current
  credential was not signed by its scoped key refuses the new one. renew then cancels nothing and says that the credential is not
  in use. Such an endpoint needs a reissue.

### Confirmation

Tests in `cmd/mashctl` with the `policy` tag cover the signature, the issue record, the time of the cancellation, each refusal, a
stopped renewal, a policy that appears in between, and a name lock lost before the push. The release gate confirms that no released
binary links the policy engine.

## Pros and Cons of the Options

### A. Scoped key and engine write

* Good, because it uses the same path as a reissue.
* Bad, because it takes the policy lock twice.

### B. Scoped key and the ordinary cancellation

* Good, because it is the smaller change.
* Bad, because the policy record in force goes stale, and the push is not compared with what the servers have.

### C. Refuse

* Good, because it is the least code.
* Bad, because the only other way to a new credential is a reissue, which replaces the key and needs the endpoint's own hands.

## More Information

[ADR 0249](0249-reissue-under-a-policy-signs-with-the-scoped-key-and-revokes-the-old-user-key-in-one-push.md) for a reissue.
