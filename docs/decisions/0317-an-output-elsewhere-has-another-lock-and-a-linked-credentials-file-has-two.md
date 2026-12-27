---
status: accepted
date: 2026-12-27
decision-makers: the mash maintainers
---

# An output elsewhere has another lock, and a linked credentials file has two

Amends: ADR-0312

## Context and Problem Statement

[ADR 0312](0312-the-package-installs-a-renewed-credential.md) says that a program with the Go package and mash's
commands cannot write the credentials file at the same time, and that everything the package writes is in the folder of
that file. Neither holds for every path. Which lock does `mashctl endpoint reissue` take, and where are the files when
the path is a link?

## Decision Drivers

* A record says what the code does.
* No new lock for a case that a person meets only by replacing a credential while a renewal arrives.

## Considered Options

* A. Correct the text.
* B. `mashctl` also takes the lock beside every output.

## Decision Outcome

Chosen option: A. Nothing in the code changes.

* `mashctl endpoint create` and `reissue` take `<credentials file>.lock` when they write the endpoint's own file in
  mashctl's configuration folder. With `--out` to another path they do not take the lock beside that path. They lock the
  endpoint's own file and, for the output, a file in the folder `locks` of the configuration folder. A program whose
  `Options.Credentials` is that other path does not meet these locks.
* The package reads the file again just before it replaces it, and replaces nothing when it has changed. A `reissue`
  that writes between that read and the replacement is overwritten.
* When the path in `Options.Credentials` is a link, the package replaces the file that the link points to. The temporary
  file is made beside that file, which has a lock file beside it too. The program then needs write access to both
  folders.

### Consequences

* Good, because the record is right.
* Bad, because a renewal that arrives in the same moment can overwrite what `reissue --out` wrote to such a path.

### Confirmation

None: the behaviour is as before.

## Pros and Cons of the Options

### B. A lock beside every output

* Good, because the two could not cross.
* Bad, because a lock file would appear beside every file that `--out` names, which the hashed name avoids.

## More Information

Issue #3210. The lock of `mash join --replace` is not part of this record: #3220.
