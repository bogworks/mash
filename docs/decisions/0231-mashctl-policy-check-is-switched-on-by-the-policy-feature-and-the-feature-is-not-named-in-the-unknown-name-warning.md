---
status: accepted
date: 2026-12-08
decision-makers: mash lead, per the policy contract (REQ-017, "switched off until 0.6.0")
---

# mashctl policy check is switched on by the policy feature, and the feature is not named in the unknown-name warning

Amends: ADR-0214

## Context and Problem Statement

The policy contract (REQ-017) merges policy work to main continuously, switched off, and every release gate confirms that
nothing of it can be reached in the released binaries. `mashctl policy check` is the first command of that work.
[ADR 0214](0214-experimental-features-are-switched-on-by-a-flag-a-variable-or-a-config-key.md) gives experimental features
one switch, and says an unknown name is warned about with the list of known names (`known: events`). That list is pinned in
the specification and the generated reference for `mash`. A new known name `policy` would appear in it, and so name the
feature in released documentation before it is released.

## Decision Drivers

* With the switch off, `mashctl policy` is an unknown command, absent from help, the specification and the reference.
* No released text names a feature that is not released.
* ADR 0214's switch, not a second mechanism.

## Considered Options

* A. Add `policy` to the known names and let the warning list it.
* B. Add `policy` to the known names, keep it out of the warning's list (`features.Unlisted`), and read the switch through
  ADR 0214's variable and config key.
* C. A separate variable for policy.

## Decision Outcome

Chosen: B. `MASH_FEATURES=policy` or `"features": ["policy"]` in `config.json` puts `mashctl policy check FILE` on the
command line. `mashctl` has no `--feature` flag. With the switch off the verb is not dispatched and answers as any
unknown word does. The unknown-name warning keeps listing `events` only; a name in `features.Unlisted` is known and works
but is not listed. When policy is released, `policy` leaves `Unlisted` and the specification texts are updated with it.

### Consequences

* Good, because nothing in a released binary's help, specification or reference names the feature.
* Good, because it is ADR 0214's switch and shape.
* Bad, because someone who types `policy` in a list gets no warning that it is experimental until it is released.

## Pros and Cons of the Options

* A. Good, because it is the least code. Bad, because released help and the generated reference would name an unreleased
  feature, against REQ-017.
* B. Good, because nothing released names the feature and it keeps ADR 0214's switch. Bad, because a typo-checker user
  gets no "experimental" warning for `policy` until release.
* C. Good, because it is isolated. Bad, because it is a second mechanism beside ADR 0214's, with its own documentation.

### Confirmation

`TestPolicyUnreachableWithoutSwitch` and `TestPolicySwitchSources` (`cmd/mashctl`), `TestPolicyIsKnownButUnlisted`
(`internal/features`).

## More Information

Amends [ADR 0214](0214-experimental-features-are-switched-on-by-a-flag-a-variable-or-a-config-key.md). Policy contract
REQ-012 (the command) and REQ-017 (switched off until 0.6.0). The code is `cmd/mashctl/policy_check.go` and
`internal/features/features.go`.
