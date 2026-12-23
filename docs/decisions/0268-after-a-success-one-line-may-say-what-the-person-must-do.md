---
status: accepted
date: 2026-12-23
decision-makers: the mash coordinator (mash-lead)
---

# After a success, one line may say what the person must do

## Context and Problem Statement

The rule "An error is one line on stderr, and at most one hint" in `spec/rules.json` ends: "No hint on success, and no
'next step' lines." `mashctl endpoint reissue` cancels the old credentials. A session that holds them stops working, and
a join file written with `--out` does nothing until it is installed on the other machine. `Reissued credentials for ...`
says neither (#2500). May a success say what the person must do next?

## Decision Drivers

* A person is told what the command they just ran now requires of them.
* A success stays short: no tips, no advice, no list of what could be done next.
* The line claims nothing that did not happen.

## Considered Options

* A. One line after a success, only for what the person must do because of what the command just did.
* B. Keep the rule: no next step on success, and leave it to `--help` and the documents.

## Decision Outcome

Chosen: A. This narrows that one clause; the rest of the rule stands.

After a success, one line may say what the person must do because of what the command just did. For `endpoint reissue`:
the old credentials stopped working, so sessions restart, and with `--out` the join file is installed with
`mash join FILE --replace`. The line is not printed when the run cancelled no key, with `--dry-run`, or with `--json`.
Everything else on success stays without hints.

`endpoint create` already prints the lines under `To use it from a session you start yourself:` (#1100).

The amended rule is in `rules_next` of `spec/next.json`
([ADR 0164](0164-planned-output-is-written-in-x-output-next-and-spec-next-json-and-rendered-as-the-gate-1-demo.md)), where it
replaces the rule of the same name. `spec/rules.json` keeps the earlier words until the amended rules move there.

### Consequences

* Good, because a person learns that a session was signed out when it happens, not when mail stops.
* Bad, because until the amended rules move, `spec/rules.json` and the generated reference still carry the old clause.

### Confirmation

`cmd/mashctl/detail_block_test.go` (the line's text and where it is not printed) and
`cmd/mashctl/endpoint_killed_test.go` (a stopped create or restore claims nothing).

## Pros and Cons of the Options

### A. One line, only for what the person must do

* Good, because the person is told at the moment the duty arises.
* Bad, because a success is now sometimes two lines, and each new case is a judgement.

### B. No next step on success

* Good, because a success is always one line and the rule needs no judgement.
* Bad, because a signed-out session is found only when its mail stops.

## More Information

Issue #2500; pull request #2501.
