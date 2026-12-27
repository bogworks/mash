---
status: accepted
date: 2026-12-24
decision-makers: the mash maintainers
---

# An output is locked, and a pending file that may be needed is kept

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

1. `create` and `reissue` take the lock of the address's creds file (`<creds file>.lock`, which `renew` takes too) and
   then the lock of the output, before they read what they act on. `reissue` looks at `PATH` once before the locks, to
   refuse early, and reads it again under them, as it does whether a `--public-key` key is revoked. The output's lock is a file in the `locks` folder (mode
   0700) of the config folder, named by a hash of the absolute path of `PATH` with the symlinks of its folder resolved,
   so that no file is made beside `PATH`; with no config folder it is `PATH.lock`. Nothing is written into a lock file.
   When another run holds one, the command is refused with `another run is writing PATH; run this again later`.
2. One function removes `PATH.pending`, under the lock and only while the file holds the run's key, in three cases: the
   run made or resumes it, or with `--public-key` finishes the rotation it marks, and `PATH`, read back, holds its key;
   or a run that is refused and leaves nothing to finish
   removes the `.pending` file it made; or another reissue changed the key while the run ran, so its key is dead and the
   file goes, whether the run made or resumed it. A run refused in the second case may already have recorded, sent or
   revoked something, in four places: a reissue with no policy refused at the revoke step (the new key's issue record is
   written), a reissue refused after the old key was revoked or lost keys were cancelled again, a create that loses the
   race for the address after its issue record, and a policy create refused after the account write. In every other case
   a file of an earlier run is kept and named, and so is one after an unclear failure.
3. A rotation that finds a `PATH.pending` that is not its own marker refuses before anything changes, and so does a
   `create` with `--public-key`, before it writes anything. When the file is the marker of a key the directory already
   names, the refusal says that the `reissue` it belongs to finishes it, and gives that command; `create` and `reissue`
   without `--public-key` say the same.

A run that wrote its output and could not remove `PATH.pending` is not a success: it exits 1 and names the file. A seed
left there would make the next `reissue` finish with that key instead of making a new one. Neither is a run whose
output, read back, does not hold its key: the file is kept, and the hint is the same command.

A refusal that keeps a `PATH.pending` gives a hint that, followed as printed, finishes the file or clears it from that
path, in one step or through the hint of the refusal it runs into: `mashctl endpoint reissue` when the staged key can be
the endpoint's, else `mv -n` of the file in the way to the first free name of `.old`, `.old.1`, `.old.2` and on, followed
by the run it stopped. No such hint removes a file or writes over one, since a `.pending` file may be the only copy of a
seed. Three kinds of refusal are apart: with an issue record that is damaged, incomplete or full past what `mashctl init`
raises there is no hint; a failure that a rerun finishes (the servers, the clock) says the same command; and a refusal of
the `--public-key` key itself says to make another key, whose run then says what to do with the file, except that when
`PATH.pending` is that key's own marker and the key is revoked or has no room, the hint moves the marker aside first: a
run with another key would otherwise be sent back to the refused one.

A dry run takes no lock. `renew` takes the creds lock as before.

### Consequences

* Good, because a run cannot remove a seed that another run, or its own rerun, needs.
* Good, because a refused run that leaves nothing to finish leaves no private key behind, and such a refused
  `--public-key` rotation does not block the next key at its path.
* Bad, because pending files of earlier runs and of unclear failures stay until the person moves them.
* Bad, because lock files collect in the config folder, one for each output path.
* Bad, because a run whose `--out` is another endpoint's own creds file does not meet that endpoint's `renew`, which
  takes only the lock of its own creds file.
* Bad, because two config folders, or two spellings that differ only in case on a filesystem that ignores case, give one
  output two locks.
* Bad, because a staged seed names no address: a seed that another address staged and never recorded is not told apart.

### Confirmation

Tests in `cmd/mashctl` cover each of the three rules.

## Pros and Cons of the Options

### Check at each place

* Good, because no file is added beside the output.
* Bad, because there are many places, and a check can be passed by a run that writes right after it.

### Lock and one removal

* Good, because there is one place to get right.
* Bad, because a lock file is made for each output path.

## More Information

Adds to the protections of [ADR 0296](0296-a-replaced-creds-or-join-file-is-backed-up-and-said-as-a-note.md).
