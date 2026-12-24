---
status: accepted
date: 2026-12-24
decision-makers: the mash maintainers
---

# An output is locked, and a pending file is removed only when the output holds its key

## Context and Problem Statement

`mashctl endpoint create` and `reissue` keep a staged seed or a rotation marker in `PATH.pending` while they work. Two
runs with the same `--out` could write over or remove each other's file
([#3059](https://github.com/bogworks/mash/issues/3059), [#3064](https://github.com/bogworks/mash/issues/3064)). The file
can be the only copy of the seed of a live key.

## Decision Drivers

* A seed that may be needed is not lost.
* A file that is not mashctl's is not changed.
* Little code, and no new flag.

## Considered Options

* Check for another run's file at each place that writes or removes one.
* Lock the output for the whole run, and remove a pending file in one place only.

## Decision Outcome

Chosen: lock the output for the whole run, and remove a pending file in one place only.

1. A run holds `PATH.lock`, and `reissue` also the lock of the address's creds file, before it looks at `PATH`. Nothing
   is written into a lock file. When another run holds one, the command is refused with
   `another run is writing PATH; run this again later`.
2. `PATH.pending` is removed only by the run that made or resumes it, after `PATH`, read back, holds its key. A run that
   is refused or fails keeps it and names it.
3. A rotation that finds a `PATH.pending` that is not its own marker refuses before anything changes.

A dry run takes no lock. `renew` takes the creds lock as before.

### Consequences

* Good, because a run cannot remove a seed that another run, or its own rerun, needs.
* Bad, because pending files of refused runs stay until the person moves them.
* Bad, because after a refused `--public-key` rotation, another key at the same `PATH` is refused until the person
  moves the kept marker.
* Bad, because lock files stay beside the output.
* Bad, because a staged seed names no address: a seed that another address staged and never recorded is not told apart.

### Confirmation

Tests in `cmd/mashctl` cover each of the three rules.

## Pros and Cons of the Options

### Check at each place

* Good, because no file is added beside the output.
* Bad, because there are many places, and a check can be passed by a run that writes right after it.

### Lock and one removal

* Good, because there is one place to get right.
* Bad, because a `.lock` file is made beside the output.

## More Information

Adds to the protections of [ADR 0296](0296-a-replaced-creds-or-join-file-is-backed-up-and-said-as-a-note.md).
