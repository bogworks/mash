---
status: accepted
date: 2026-12-03
decision-makers: Randy Bias (mash maintainer)
---

# The launcher row names both copies of mash and says what to do

Amends: ADR-0191

## Context and Problem Statement

[ADR 0191](0191-a-pinned-plugin-rechecks-its-cached-mash-once-per-session-and-doctor-shows-which-mash-runs.md) gives
`mash doctor` a `launcher` row that says which mash the plugin's start script ran. Its text was `pinned mash 0.6.2; mash on
PATH is 0.6.1`: no reason, no path, no next step, and the words "pinned" and "launcher" meant nothing to a newcomer
(issue #2113, from the 0.6.2 review package's output reviews). What does the row say?

## Decision Drivers

* A newcomer reads the row with no knowledge of how the plugin starts mash.
* The row must stay under 80 columns and must still never fail doctor.
* No command of ours fixes a stale copy on the `PATH`, and the install docs forbid `curl | bash`.

## Considered Options

* Keep the one-line text.
* Say which copy runs and where, which copy a shell runs, and what to do, over several lines (chosen).

## Decision Outcome

Chosen: the row's detail has one line for each thing, and the text form puts the lines under the detail column. When
the plugin's own mash runs and a `mash` on the `PATH` is another release, the row is a warning that names both copies
and their paths, says that the `mash` typed in a shell is the other one, and ends with the step: install the plugin's
release into the folder of that `PATH` copy (the row names the folder as an absolute path, shell-quoted when it has a space or other special character, and `MASH_INSTALL_DIR` and `MASH_VERSION` as
`docs/install.md` describes them), so the installer replaces it, or remove that copy, with a link to `docs/install.md`
of the running release (the main branch for an unstamped build). When the plugin fell back to the `PATH`, the warning
says it could not use its own copy, what to do and links `docs/troubleshooting.md`. The ok rows say the plugin runs its own mash (or the file `MASH_BIN` names). The word
"launcher" stays as the row's name; the detail calls it the plugin's start script. The fix is words in the detail, not
the `fix` field, because it is not a command of ours. In JSON the detail holds the lines joined by newlines. Only the check that builds these lines may lay a detail out over
several lines in the text form, and it cleans each value from the machine itself; any other detail is one line, its
newlines escaped.

### Consequences

* Good, because a newcomer sees which file runs, which one a shell runs and the next step.
* Neutral, because `detail` in `--json` can hold newlines for these rows.
* Bad, because the row is longer than the other rows.

### Confirmation

`cmd/mash/launchercheck_test.go`, `internal/cmdcore/cmds/health_test.go` and the `launcher` row in
[mash doctor](../reference/mash-doctor.md).

## Pros and Cons of the Options

### Keep the one-line text

* Good, because it is short.
* Bad, because it names no cause, path or step.

### Name both copies and say what to do

* Good, because it answers what, why and what next.
* Bad, because it needs a multi-line detail in the shared health renderer.

## More Information

Issue #2113; [ADR 0191](0191-a-pinned-plugin-rechecks-its-cached-mash-once-per-session-and-doctor-shows-which-mash-runs.md);
ADR 0217 records the managed-launch warning this wording replaces.
