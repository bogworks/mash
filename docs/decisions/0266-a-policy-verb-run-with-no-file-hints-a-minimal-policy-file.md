---
status: accepted
date: 2026-12-23
decision-makers: the mash coordinator (mash-lead)
---

# A policy verb run with no file hints a minimal policy file

## Context and Problem Statement

[ADR 0242](0242-every-mashctl-usage-error-names-what-is-wrong-and-hints-at-the-help-of-the-verb-the-person-was-in.md)
ends every mashctl usage error, the experimental `mashctl policy` ones included, with the help of the verb. The ratified
policy contract (`contracts/0.6.0-security-policy.md`) asks `check`, `plan` and `apply` run with no file for a minimal
policy file to start from.

## Decision Drivers

* The ratified policy contract asks for the file.
* A person with no policy file needs one to start from.

## Considered Options

* Hint `mashctl policy <verb> --help`, as every other usage error does.
* Keep the minimal policy file as the hint.

## Decision Outcome

Chosen option: "Keep the minimal policy file as the hint", because the ratified contract asks for the file. This is the
one exception to ADR 0242's hint.

### Consequences

* Good, because a person with no policy file gets one to start from.
* Bad, because these three errors do not end with a help command.

### Confirmation

The `cmd/mashctl` policy tests, built with `-tags policy`, run the three commands with no file.

## Pros and Cons of the Options

### Hint the help of the verb

* Good, because every usage error then ends the same way.
* Bad, because it departs from the ratified contract.

### Keep the minimal policy file as the hint

* Good, because the hint is a file the person can save and check.
* Bad, because it is the one usage error whose hint is not a command.

## More Information

Builds on ADR 0242.
