---
status: accepted
date: 2026-12-10
decision-makers: Randy Bias (mash maintainer)
---

# mash usage errors have the shape of mashctl's, and a bad endpoint names where it was given

## Context and Problem Statement

[ADR 0242](0242-every-mashctl-usage-error-names-what-is-wrong-and-hints-at-the-help-of-the-verb-the-person-was-in.md)
gave every mashctl usage error one shape and said `mash` keeps its own unknown-flag line without a hint. The two
tools are used together, and the difference shows: `mash --bogus` said `unknown command`, `mash status extra` said
`unexpected argument "extra" for mash status`, `mash key frob` said `mash key has no command frob`, and an unknown flag
had no hint. Separately, a bad `--endpoint` or `MASH_ENDPOINT` made `mashctl status` fail with
`MASH_ENDPOINT: sap: address ...` and exit 1, even when the person had typed the flag.

## Decision Drivers

* One shape for every usage error in both tools, so a person learns it once.
* A bad value names where the person gave it.

## Considered Options

* Leave `mash` as it is (ADR 0242's position).
* Give `mash` the shape of mashctl's usage errors.

## Decision Outcome

Chosen option: "Give `mash` the shape of mashctl's usage errors", because one shape is learned once.

* Every `mash` usage error is `error: <what>` then `hint: mash <verb> --help` for the verb the person was in
  (`mash --help` at the top), exit 2, and with `--json` an object with the same two things.
* An unknown flag is `unknown flag --bogus` (its name only, never a value after `=`); an unknown command is
  `unknown command "frob"`; a stray argument is `unexpected argument "extra"`. A word that is longer than 40 characters
  or looks like a secret (an NKey seed, a JWT, a URL with a user) is not shown.
* `mashctl status`, `limits` and `init` given an endpoint that is not an address answer
  `error: --endpoint "bob" is not an endpoint address: ...` (`MASH_ENDPOINT` when it came from the environment), exit 2,
  with the hint of the verb. `mashctl endpoint` keeps its own handling, where `--endpoint` is the owner selector, and
  `mashctl doctor` keeps reporting a bad setting as a row.

This replaces the paragraph of ADR 0242 that leaves `mash` unchanged. ADR 0168 still holds: the hint is the help of the
verb, which it accepts.

### Consequences

* Good, because both tools answer a wrong command line in the same words.
* Good, because a bad endpoint names the flag or the variable the person gave.
* Neutral, because a script that read `error: unknown flag --x` alone now reads the hint line after it.

### Confirmation

`cmd/mash/usageerr_test.go` runs each shape in text and `--json`; `cmd/mashctl/endpointvalue_test.go` runs the endpoint
cases.

## Pros and Cons of the Options

### Leave mash as it is

* Good, because nothing changes for scripts.
* Bad, because the two tools answer the same mistake differently.

### Give mash the shape of mashctl's usage errors

* Good, because one shape, and a hint that always runs.
* Bad, because a script that matched the old unknown-flag line alone must read the hint line too.

## More Information

Builds on ADR 0242 and ADR 0168.
