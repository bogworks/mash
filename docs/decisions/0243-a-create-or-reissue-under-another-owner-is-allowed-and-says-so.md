---
status: accepted
date: 2026-12-10
decision-makers: mash maintainer (UX review H4 of 2026-12-09, PR #2488)
---

# A create or reissue under another owner is allowed and says so

## Context and Problem Statement

ADR 0006 says one owner is set per deployment: the `owner` setting (or `MASH_OWNER`) names the owner of a mash
install, and an endpoint's permissions confine its mail to that owner. A person who runs
`mashctl endpoint create other.demo.dave` in an install whose owner is `acme` was not told that the address is under
another owner than the one they work as, and the review asked whether `mashctl` should refuse it (UX review H4).
What does `mashctl` do?

## Decision Drivers

* Mash order 26: "a mesh has many owners". A mesh is the whole, and one person may issue endpoints for more than
  one owner.
* The maintainer's ruling on H4 (2026-12-09): do not refuse a create under another owner.
* A person must not be surprised by an address they did not mean (a typo in the first part).

## Considered Options

* Refuse a create or reissue whose owner is not the configured owner (ADR 0006 as written).
* Allow it silently.
* Allow it and say so in the success line (chosen).

## Decision Outcome

Chosen option: the third. `mashctl endpoint create` and `reissue` accept an address whose owner is not the configured
owner and add to the success line `(owner other, not your default acme)`, for example
`Created endpoint other.demo.dave (owner other, not your default acme)`; `--dry-run` says the same. Nothing else about
the address changes, and `owner` in the configuration stays the default owner, the one an unqualified name gets.
This departs from the reading of ADR 0006 that one owner is all a deployment may issue endpoints for; ADR 0006 is
otherwise unchanged: the account is shared, the owner is a setting, and names stay unique in the account.

### Consequences

* Good, because a mesh with several owners works from one `mashctl`.
* Good, because a mistyped owner is visible at once.
* Bad, because a typo in the owner is allowed and only said; `endpoint delete` and the doctor remain the ways back.
* Neutral, because permissions and the account are unchanged.

### Confirmation

`TestCreateOtherOwnerLine`, `TestOtherOwnerLineFolds` and `TestDryRunOtherOwnerLine` in `cmd/mashctl`, and the `x-output-next` case "Created for an owner other than the configured one" in
`spec/mashctl.json`.

## Pros and Cons of the Options

### Refuse

* Good, because it matches ADR 0006 as written.
* Bad, because it contradicts the ruling and order 26.

### Allow silently

* Good, because it is the smallest change.
* Bad, because a typo in the first part of the address goes unnoticed.

### Allow and say so

* Good, because it serves many owners and keeps typos visible.
* Bad, because the line is longer.

## More Information

* ADR 0006 (one owner per deployment; amended only as above), mash standing order 26.
* PR #2488 (UX area d) and the UX review H4 of 2026-12-09.
