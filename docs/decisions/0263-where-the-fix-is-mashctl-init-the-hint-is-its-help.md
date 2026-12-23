---
status: accepted
date: 2026-12-22
decision-makers: mash maintainer
---

# Where the fix is `mashctl init`, the hint is `mashctl init --help`

## Context and Problem Statement

[ADR 0168](0168-a-hint-is-a-command-that-fixes-the-problem-or-there-is-no-hint.md) prints `hint: mashctl init --config <file>` for the signing refusals, and says a doctor's hint is a command that fixes the problem. `<file>` is a placeholder, so nobody can run that line as printed, and on a new machine the setup file does not exist yet.

## Decision Drivers

* A person can run the hint as printed.
* On a new machine there is no setup file yet.

## Considered Options

* `hint: mashctl init --help`.
* `hint: mashctl init --config <file>`, as ADR 0168 has it.

## Decision Outcome

Chosen option: `mashctl init --help`. Where the fix is `mashctl init`, this is the hint of doctor and of the create and reissue refusals. The line runs as printed, and the help says how to write the setup file.

This amends ADR 0168 on two points: the hint its signing refusals print for create and reissue, and its rule that a doctor's hint carries out the fix (`--help` explains it). The rest of ADR 0168 stands. The refusals `init` prints after it has read a setup file are not covered.

### Consequences

* Good: a person can run the hint on a new machine.
* Bad: a person who still has the setup file takes one more step.

### Confirmation

The tests in `cmd/mashctl` check the hint of doctor and of the create and reissue refusals.

## Pros and Cons of the Options

### `hint: mashctl init --help`

* Good: it runs as printed and says how to write the setup file.
* Bad: it explains the fix and does not carry it out.

### `hint: mashctl init --config <file>`

* Good: one step when the setup file exists.
* Bad: `<file>` is a placeholder, so the line cannot be run as printed.

## More Information

[Pull request 2488](https://github.com/bogworks/mash/pull/2488), [issue 1100](https://github.com/bogworks/mash/issues/1100).
