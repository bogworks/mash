---
status: accepted
date: 2026-12-27
decision-makers: Randy Bias (mash maintainer; decision 330)
---

# mash join copies what it overwrites and refuses creds it cannot read

Amends: ADR-0296

## Context and Problem Statement

[ADR 0296](0296-a-replaced-creds-or-join-file-is-backed-up-and-said-as-a-note.md) has `mashctl endpoint create` and
`reissue` rename a creds or join file to `PATH.bak.<UTC time>` before they write the new one, and say so as a note.
`mash join` also overwrites files: `config.json`, and with `--replace` the creds of a running endpoint, which a renewal
may be replacing at the same time. How does it keep what it overwrites?

## Decision Drivers

* Nothing is lost: what is overwritten can be put back.
* A running endpoint never finds its creds path empty.
* A join that fails changes nothing.
* The backup holds the bytes that were in fact overwritten.

## Considered Options

* Move the old file aside, as `mashctl endpoint create` does.
* Copy the old file to the backup name, then replace it in one step.
* Refuse to overwrite.

## Decision Outcome

Chosen: copy, then replace in one step. It applies ADR 0296 to `mash join` with these differences:

* `config.json` is backed up too, when the join rewrites it.
* The old file is copied (mode 0600), not moved: its path holds a file at every moment.
* A join that fails removes the backups it made and says nothing of them: the files are as they were.
* Creds that cannot be read cannot be copied. They are refused, as `mashctl endpoint create` refuses them, and nothing
  is changed. The hint moves the file aside with `mv -n` and runs the join again.
* Only a path that does not exist counts as nothing there. A link to a missing file, or any other failure to look a
  path up, stops the join before anything is written.
* A file with a creds file's user JWT block counts as a creds file, also when the JWT in it no longer decodes. It is
  backed up and replaced. The check is shared, so `mashctl endpoint create` and `reissue` do the same. A seed or a PEM
  key without that block is still a private key, which is never replaced.
* `mash join --replace` takes the creds lock that a renewal takes (`<creds>.lock`, and the target's for a link) before
  it looks at the old creds, and holds it to the end of the run or of its rollback. When another writer holds it too
  long, the join changes nothing and says so.

### Consequences

* Good, because a renewal cannot land between the backup and the replacement and be lost.
* Good, because damaged creds, which `mash doctor` answers with `mash join <file> --replace`, are replaced by it.
* Bad, because creds that cannot be read need one command by hand first.
* Bad, because `--replace` needs a folder it can write a lock file into, beside a link's target too.

### Confirmation

Tests in `cmd/mash`, `internal/config`, `internal/joinfile` and `cmd/mashctl`.

## Pros and Cons of the Options

### Move the old file aside

* Good, because it works without reading the file.
* Bad, because the creds path is empty for a moment, and a failed join has to move the file back over whatever is there.

### Copy, then replace in one step

* Good, because the path is never empty and a rollback has less to undo.
* Bad, because the file must be read.

### Refuse to overwrite

* Good, because nothing changes.
* Bad, because `--replace` is the person asking for the replacement.

## More Information

Decision 330. [ADR 0213](0213-protections-that-guard-only-the-person-are-warnings-and-private-keys-stay-protected.md)
keeps private keys protected; [ADR 0296](0296-a-replaced-creds-or-join-file-is-backed-up-and-said-as-a-note.md).
