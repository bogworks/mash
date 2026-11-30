---
status: proposed
date: 2026-11-30
decision-makers: the mash maintainers; pending the maintainer's ruling on the policy contract's entry condition
---

# The policy signer carries another tool's scoped signing keys and refuses only zone keys

Amends: ADR-0124

## Context and Problem Statement

[ADR 0124](0124-the-reconciles-yes-acts-only-on-the-plan-the-person-read-and-an-adopted-accounts-first-apply-drops-the-signing-keys-mash-did-not-make.md)
made the first apply of an adopted account drop the signing keys mash did not make, and every later generation refuse
them. In an account that another tool shares, the first apply breaks that tool, and later every list set is refused,
including one that narrows access, which is a security change that cannot then be applied.

[ADR 0131](0131-mash-stands-alone-everything-works-without-homerange-or-any-upward-dependency-first.md) superseded ADR 0124 and withdrew
adoption, but kept the first-apply reconcile as part of the standalone engine, and the signer still drops and refuses
as ADR 0124 described. This record replaces that rule wherever it applies.

[ADR 0203](0203-mashctl-carries-another-tools-scoped-signing-keys-and-refuses-only-zone-keys.md) already carries such keys
in the 0.5.x signer of `internal/apply` and refuses only a zone key. The reason holds here: mash is a tenant of the NATS
account and not its owner (the maintainer's ruling, 2026-11-23). The signer of the 0.6.0 policy engine
(`policyserve.Issuer`) still follows ADR 0124.

## Decision Drivers

* mash conforms to the account it rides on and does not assume it is the only tenant.
* A list set that narrows access must always be applicable.
* A real zone policy from an older release ([ADR 0091](0091-there-are-no-zones-mail-keeps-the-five-token-subject-and-the-address-is-the-fence.md))
  must still be caught.
* One rule for both signers, so the two paths do not disagree about the same account JWT.

## Considered Options

* A: carry other tools' scoped signing keys on every generation and refuse only a zone key, as ADR 0203 (chosen).
* B: A, plus a read-only audit of foreign keys whose template may reach mash subjects.
* C: keep the drop, as an explicit operator opt-in per key.
* D: refuse a foreign key only when a generation widens access.

## Decision Outcome

Chosen option A, because it is the rule ADR 0203 already applies to the other signer, it breaks no other tool, and it
never blocks a narrowing list set.

* **Carried.** Plain signing keys and every scoped signing key that is not an owner group key of the key store are
  carried unchanged, key and scope, on every generation, the first included. Nothing is dropped, so the issuer check
  that guarded the drop is not run.
* **Refused.** A scoped key whose template carries a zone line (`apply.IsZoneScope`) is a zone key. `Sign` and `Kept`
  refuse it on every generation, naming it by the start of its public key.
* **Rebuilt.** mash's own owner group keys are rebuilt from the list set as before, and other owners' group keys are
  kept as before.

Only ADR 0124's drop sentence ("The first apply drops the non-mash signing keys", and its amendment of ADR 0059) is
replaced. Its `--yes --plan` part stands. The policy engine is switched off ([ADR 0129](0129-the-policy-commands-are-not-part-of-v0-5-0-and-the-engine-stays-internal-until-it-works-standalone.md)),
so no released binary changes.

### Accepted risk

A policy fences the users that mash's own keys sign. It does not fence the users that another issuer in the account
mints, whose templates may reach mash subjects. This is the exposure ADR 0203 accepted for the 0.5.x signer, now accepted
on the policy path too. Whoever owns the account removes a key that should not be there.

### Consequences

* Good, because the first apply no longer breaks another tool's credentials.
* Good, because a narrowing list set is signed beside another tool's scoped key.
* Good, because both signers apply one rule.
* Bad, because the policy signer signs an account JWT carrying scoped keys whose reach it does not check.
* Neutral: the issuer fields of `policyserve.Issuer` (`AdminUser`, `AdminIssuer`, `ConnectedIssuers`) existed only for the
  drop and are removed; `admin.CheckIssuersKept` stays in `internal/admin`.

### Confirmation

`internal/policyserve/signer_test.go`: `TestSignCarriesAnotherToolsScopedKeyUnchangedOnEveryGeneration`,
`TestSignSignsANarrowingListSetBesideAnotherToolsScopedKey`, `TestSignAndKeptRefuseAZoneKeyOnEveryGeneration`,
`TestZoneKeyIsNamedNotTheForeignKeyBesideIt` and `TestKeptCarriesAnotherToolsScopedKey`; and
`internal/policyserve/kept_signers_test.go`: `TestSignKeepsTheConfiguredAccountSigningKey`.

## Pros and Cons of the Options

### A: carry and refuse only a zone key (chosen)

* Good, because it matches ADR 0203 and needs no new mechanism.
* Good, because no generation is refused for a key mash did not make.
* Bad, because the reach of a carried key is not checked (the accepted risk above).

### B: A plus a read-only audit of foreign keys

* Good, because an operator would see a foreign key whose template may reach mash subjects.
* Bad, because it is new scope. The policy contract decides it, not this record.

### C: keep the drop as an explicit operator opt-in per key

* Good, because an operator could still remove a key on purpose.
* Bad, because it is new scope (a per-key choice and a place to record it), and this record does not decide it.

### D: refuse a foreign key only when a generation widens access

* Good, because a narrowing list set would be signed.
* Bad, because it needs a classifier of widening and narrowing, and the first apply would still drop the keys.

## More Information

ADR 0124 is itself marked superseded by [ADR 0131](0131-mash-stands-alone-everything-works-without-homerange-or-any-upward-dependency-first.md);
this record amends the signer behaviour it described, which the code still has. [ADR 0203](0203-mashctl-carries-another-tools-scoped-signing-keys-and-refuses-only-zone-keys.md)
is the rule applied here. The code is `internal/policyserve/signer.go`.
