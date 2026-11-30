---
status: accepted
date: 2026-11-30
decision-makers: Randy Bias (mash maintainer), by his ruling that mash is a tenant of the NATS account and should not assume it is the only one (2026-11-23, again 2026-11-30); the planner's defect assignment
---

# mashctl carries another tool's scoped signing keys and refuses only zone keys

Amends: ADR-0158

## Context and Problem Statement

[ADR 0158](0158-mashctl-carries-the-accounts-plain-signing-keys-and-still-refuses-scoped-ones.md) made mashctl carry
the plain signing keys of the account JWT that it did not create, and kept refusing scoped ones: "Scoped foreign keys
are still refused. A scoped signing key mashctl did not create ... is refused as ADR 0059 says ...; `diff` and `drift`
report it." The refusal rested on the reading that any scoped signing key mashctl did not create is a zone key, left by
the zone policy of an older release ([ADR 0091](0091-there-are-no-zones-mail-keeps-the-five-token-subject-and-the-address-is-the-fence.md)).

That reading assumes mash is the only user of the account. A NATS account is the operator's and may be shared with other
tools, and mash is a tenant of it (the maintainer, 2026-11-23: health is about mash's own things; 2026-11-30: mash
"should not ASSUME" it is the only tenant). With another tool's scoped signing key in the account, the zone-removal guards
fire, `drift` reports a zone policy that does not exist, and `endpoint delete` and `endpoint reissue` refuse to write a
revocation until the operator removes a key that is not mash's to remove.

## Decision Drivers

* mash conforms to the account it rides on and does not assume it is ours.
* The zone-removal guards of ADR 0091 must still catch a real zone policy, so no restriction is silently lost.
* No new record: mash keeps no list of other tools' keys, and the old release's zone key files are not read.
* The exposure of carrying a key mash did not create must be stated, with the ruling that accepts it.

## Considered Options

* Keep ADR 0158 as written: refuse every scoped signing key mashctl did not create.
* Recognise a zone key by the zone key files the old release kept, and count only those.
* Recognise a zone key by its template: a scoped key is a zone key only when its template carries a line of the old
  zone compiler's shape; carry every other scoped key unchanged (chosen).

## Decision Outcome

Chosen option: recognise a zone key by its template, because it is exactly what ADR 0091 guards, it reads no file and
records nothing, and it works from any host. The zone compiler of an older release issued two shapes no other mash code
issues: on every zone key, the five-token tag lines `agents.<verb>.*.<owner>.{{tag(allow)}}` (and `{{tag(deny)}}` where a
zone had deny exceptions), for the verbs mail, prompt and status; and, where a zone had wildcard grants, six-token
`agents.mail.*.<owner>.<zone>.*` lines. The 0.6.0 policy templates are four tokens, `agents.<verb>.<owner>.{{tag(allow)}}`,
and do not match. The key files option fails open where mashctl runs on another host
or key folder than the one that applied the zones, which would let a zone policy pass the guards.

* **A zone key is still refused.** A scoped signing key whose user-scope template carries either shape above
  (`apply.IsZoneScope`) is a zone key. The zone-removal guards (`AppliedZonePolicy`) count it, `drift` reports it as
  `zone-policy-applied`, and a revocation refuses before any push, naming it by public key and role.
* **Another tool's scoped key is carried.** Any other scoped signing key mashctl did not create belongs to someone else. A
  revocation keeps it unchanged in the account JWT it re-signs (only the revocation list changes), `drift` reports nothing
  for it, and no message calls it a zone key.
* **Unchanged:** a scoped configured `signing_key` is still refused, and `drift` reports it whatever its template; plain keys are carried as ADR 0158 says; owner group
  signers are mash's own and are excluded as before. The switched-off 0.6.0 policy paths (the policy server and
  `policy apply`) are not changed by this record; the 0.6.0 policy contract decides how they treat other tools' keys.

Only the sentence "Scoped foreign keys are still refused" of ADR 0158 is replaced. ADR 0158's other rules and ADR 0059's
issuer, subject, signature and TLS checks stand.

### Accepted risk

mashctl signs, with the operator key, an account JWT that holds a scoped signing key it did not create, and whose
permission template mash cannot vouch for. Whoever added that key can mint users of the account with the permissions its
template gives, and mashctl will neither remove nor report it. This is the same exposure ADR 0158 accepted for plain keys:
the key is already in a JWT the operator signed, mashctl only preserves it, and removing it is the business of whoever
owns the account. A scoped key whose template happens to carry a line of the zone compiler's shape is treated as a zone
key and refused, so a foreign tool that writes mash-shaped mail lines is refused, not silently carried.

### Consequences

* Good, because mash works in an account shared with another tool that uses scoped signing keys, without the operator
  removing that tool's keys first.
* Good, because a real zone policy from an older release is still caught by every guard.
* Bad, because mashctl now re-signs an account JWT carrying scoped keys whose reach it does not check.
* Neutral: the operations guide's revocation section says the same.

### Confirmation

`internal/apply/zonepolicy_test.go`: `TestIsZoneScope`, `TestHasZoneScopeIgnoresForeignScopedKeys`,
`TestForeignScopedKeyIsNoZoneAndNoDrift` (a foreign scoped key alone gives no zone policy and no drift; a zone key still
trips the detector, drift and the revocation refusal) and `TestRevokeCarriesForeignScopedSigningKeys` (the pushed JWT
still carries the foreign scoped key unchanged).

## Pros and Cons of the Options

### Keep ADR 0158 as written

* Good, because mashctl never signs a JWT carrying a scoped key whose template it has not checked.
* Bad, because mash refuses to write revocations, and reports a zone policy that is not there, in any account shared with
  a tool that uses scoped signing keys: it assumes the account is its own.

### Count only the old release's zone key files

* Good, because a key counts as a zone key only if mashctl once created it.
* Bad, because it reads files ADR 0091 left unread, and fails open where mashctl runs on another host or key folder than
  the one that applied the zones: a zone policy would pass the guards and a restriction would be silently lost.

### Recognise a zone key by its template (chosen)

* Good, because it matches what the old zone compiler issued on every zone key, with or without wildcard grants, reads nothing and records nothing, and works from
  any host.
* Bad, because a foreign scoped key is carried without mash checking its reach (the accepted risk above).

## More Information

Pull request #1980 makes the change. [ADR 0158](0158-mashctl-carries-the-accounts-plain-signing-keys-and-still-refuses-scoped-ones.md)
is the record this amends; [ADR 0059](0059-mashctl-checks-who-issued-the-account-jwt-carries-only-its-own-signing-keys-and-requires-tls-for-admin-connections.md)
and [ADR 0091](0091-there-are-no-zones-mail-keeps-the-five-token-subject-and-the-address-is-the-fence.md) stand as amended.
