---
status: accepted
date: 2026-12-03
decision-makers: Randy Bias (mash maintainer)
---

# The last line of a doctor over several endpoints counts skipped checks

Amends: ADR-0192

## Context and Problem Statement

A doctor run for one endpoint ends `No problems. 2 checks were skipped.` when a row was skipped and nothing failed (#2133).
[ADR 0192](0192-doctor-checks-every-installed-endpoint-when-none-is-chosen.md) has a bare `mash doctor` with several
endpoints installed end `No problems.` or the totals with `See it: ...`, and says nothing of skipped checks. A bare run
could therefore end `No problems.` while an endpoint's checks were skipped. Should the last line of every doctor run
count skipped checks?

## Decision Drivers

* One rule for the last line, whether one endpoint is checked or several.
* A skip is not a failure: the verdict and the exit status do not change.
* The totals already sum problems and warnings across the endpoints.

## Considered Options

* Leave the several-endpoint line as ADR 0192 records it.
* Count skipped checks in the last line of every doctor run, summed across endpoints (chosen).

## Decision Outcome

Chosen: the last line of every `mash doctor` and `mashctl doctor` run counts the checks that were skipped, summed across
the endpoints checked, when none failed. With several endpoints: `No problems. 2 checks were skipped.`, or with a warning
`1 warning. 2 checks were skipped. See it: mash doctor --endpoint <address>`. When a problem was found the count is not
said, as for one endpoint. The machine-wide `claude` row counts once for each endpoint, as ADR 0192 says of problems.
Skips change neither the problem count nor the exit status. JSON is unchanged.

This amends the text of ADR 0192 only; the rest of it stands.

### Consequences

* Good, because no doctor run says `No problems.` while hiding a skipped check.
* Neutral, because a machine-wide skip is counted once for each endpoint.

### Confirmation

`internal/cmdcore/cmds/health_several_test.go` checks the last line with skips, with a warning and with a problem.
`spec/mash.json` records the output.

## Pros and Cons of the Options

### Leave the line as it is

* Good, because nothing changes.
* Bad, because the same run reads differently by the number of endpoints installed.

### Count skipped checks everywhere

* Good, because one rule covers every run.
* Bad, because a skip in a machine-wide row is counted once for each endpoint.

## More Information

* Amends [ADR 0192](0192-doctor-checks-every-installed-endpoint-when-none-is-chosen.md).
* #2133.
