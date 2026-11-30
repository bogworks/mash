---
status: accepted
date: 2026-11-30
decision-makers: Randy Bias (mash maintainer), option 4 of the per-endpoint mechanism; contract "mash 0.6.0 security policy" r8 (contracts/0.6.0-security-policy.md), REQ-001, REQ-004
---

# Policy permissions are one scoped key and one literal template per endpoint, and the tag path is removed

## Context and Problem Statement

ADR 0102 compiled a list set into one scoped signing key per owner group, with allow and deny tags on every user
credential and a deny sentinel. A policy change that narrowed a sender then had to re-issue its credential and revoke
the old one. Contract r8 (REQ-001, REQ-004; Randy's option 4, account tags rejected) replaces this with one scoped key
and one complete template per endpoint, and a credential that carries only its name. PR-A (`CompileEndpoints`) and PR-B
(the size budget) added that path beside the old one. Which path does the engine keep?

## Decision Drivers

* A credential holds no reach of its own, so narrowing and widening are the same act, a template change, with no
  revocation and no credential issued (REQ-004; ADR 0097: the server closes the open connections of that key only).
* One mechanism, not two (REQ-001: "There are no tags and no group templates").
* The engine stays switched off (ADR 0129); the released 0.5.x zone policy in `internal/apply` is not touched.

## Considered Options

* Per-endpoint keys and literal templates only; the tag path is removed (chosen).
* Keep both paths and choose per list set.

## Decision Outcome

Chosen option: "Per-endpoint only".

* `listset.Compiled` is the per-endpoint form: `Owner` and `Endpoints` (sender, name, permissions). `Compile`, `Check`,
  `ReachOf`, `SizeCheck`, `DigestCompiled`, `Show`, `Explain` and `DryRun` work on it. The tag names, the deny
  sentinel, the deny-key logic, the group `Template` and the tagged `User` are removed. `Check` refuses any `{{`
  in a template line. The plan lists changed endpoints, not tags.
* `policyapply` keys signers by endpoint (`Candidate.Signers`: sender to public key; role = the sender address).
  The re-issue machinery that existed for tagged credentials is removed: the expected-change and ordering logic for
  narrowed senders, the rotation, the old-key inventory, revocation on a narrowing, and the probe tags. The record-level
  work (proof of a write, the check before a push, the applied-record base, the partial-apply exception, forward-only
  finish of ADR 0205) is unchanged.
* `policyserve` signs one scoped key per endpoint from the key store, and signs probe credentials with the endpoint's
  own key. The key store gains `EndpointKey` and `EndpointPublics` beside `GroupKey` and `GroupPublics`, which the
  released 0.5.x path still uses.
* How endpoint keys are derived and held is OP-17 and remains open: keys are random and stored as files; no
  derivation scheme is chosen here.

This supersedes ADR 0102, and the narrowing-by-re-issue rules that ADR 0114 and ADR 0119 describe for tagged
credentials.

### Consequences

* Good: a narrowing needs no revocation and no new credential; a removed endpoint is refused because its key leaves
  the account JWT.
* Bad: the account JWT grows with the endpoints (about 486 endpoints under the 1 MiB limit; REQ-019).

### Confirmation

* `internal/listset` tests prove that the compiled templates give each sender and verb exactly the reach of the list
  set, and that `Check` refuses a template with a `{{`; `git grep` finds no tag name in `internal/listset`.
* `internal/policyapply`, `internal/policyserve`, `internal/policydoc`, `internal/policyview` and `internal/ctlkeys`
  tests pass with endpoint-keyed signers; `go build ./...` and `go vet ./...` are clean.

## Pros and Cons of the Options

### Per-endpoint keys and literal templates only

* Good, because a narrowing is one template change with no revocation and no credential issued.
* Good, because there is one compile path to check and to explain.
* Bad, because the account JWT grows with every endpoint.

### Keep both paths and choose per list set

* Good, because small accounts would keep the smaller JWT.
* Bad, because two mechanisms need two proofs, two sets of tests and two explanations of the same file.

## More Information

* supersedes: [0102](0102-list-set-permissions-are-one-template-per-owner-group-with-allow-and-deny-tags-and-a-deny-sentinel.md).
* ADR 0097 (a template change closes the open connections of that key), ADR 0205 (forward-only finish), ADR 0129
  (switched off).
* Contract mash 0.6.0 security policy r8, REQ-001, REQ-004, REQ-019, and OP-17 (key derivation, open).
