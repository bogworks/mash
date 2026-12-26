---
status: accepted
date: 2026-12-24
decision-makers: Randy Bias (mash maintainer; decision 330, group 3)
---

# A replaced creds or join file is backed up and said as a note

Amends: ADR-0213

## Context and Problem Statement

[ADR 0213](0213-protections-that-guard-only-the-person-are-warnings-and-private-keys-stay-protected.md) turns the checks
that guard only the person into warnings: `warning: <text>` on standard error, and the command goes ahead. Row R21, the
overwrite of a file that is not a key, was left to a later change. `mashctl endpoint create` and `reissue` now replace a
creds or join file at the output path. What do they say when they do?

## Decision Drivers

* Nothing is lost: the old file can be put back.
* There is nothing for the person to fix.
* The command says what it did, and only when it did it.

## Considered Options

* Refuse, as before.
* Warn, as the other rows of ADR 0213 do.
* Back the file up and say so once, as a note.

## Decision Outcome

Chosen: back the file up and say so once, as a note (decision 330, group 3). The old file is renamed to
`PATH.bak.<UTC time>` and the new one is written. After the command succeeds, standard error says
`backed up PATH to PATH.bak.TIME`, with no `warning:` in front. A command that fails after the rename names the backup in
its error instead. This is row R21 only: the other rows of ADR 0213 stay warnings, and private keys are still never
overwritten.

Where `PATH.pending` exists (the staged seed or rotation marker of a run that did not finish), an existing file at `PATH`
is not backed up: it is refused as it was before this decision, unless it is the file that run wrote. So the backup opens
no new way to a staged key or a marker.

### Consequences

* Good, because a rerun or a new `--out` to a used path goes ahead and the old file is still there.
* Bad, because backups stay beside the output until the person removes them.
* Bad, because a run that was stopped after it staged its key and before it moved the old file aside is not finished by
  the same command: the person moves the old file first.

### Confirmation

Tests in `cmd/mashctl` cover the note, the backup and the refusal beside `PATH.pending`.

## Pros and Cons of the Options

### Refuse, as before

* Good, because nothing at the path changes.
* Bad, because it stops the person for their own file.

### Warn

* Good, because it is what the other rows do.
* Bad, because there is nothing to fix.

### Back the file up and say a note

* Good, because the command goes ahead and the old file is kept.
* Bad, because files collect beside the output.

## More Information

Decision 330, group 3. Row R21 of [ADR 0213](0213-protections-that-guard-only-the-person-are-warnings-and-private-keys-stay-protected.md).
