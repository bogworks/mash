---
status: accepted
date: 2026-12-10
decision-makers: Randy Bias (mash maintainer)
---

# A key learned outside the directory poll is no replacement

Amends: ADR-0210

## Context and Problem Statement

[ADR 0210](0210-a-directory-write-reads-only-the-newest-record.md) lets the poll read one message when the stream moved by one
and the message count stayed the same, provided the newest message's key is one the endpoint holds: a held key with a flat count is
a replacement. That reasoning assumes every held key arrived through the poll. It does not hold for a key that sender lookup
(`reloadSender`) or `learn` installed outside the poll. A record can be removed with no marker (a raw message delete) while a new key
is added in the same interval; the count stays flat, and if sender lookup already learned the new key, the poll takes the insertion
for a replacement. The removed record then stays trusted until the forced reload (issue #2086).

## Decision Drivers

* A record the stream no longer holds must not stay trusted because of how the count happened to balance.
* The fix must not cost a full reload on every write, only where the count cannot be explained.
* A mark must not be lost by the load that is meant to clear it.

## Considered Options

* Keep ADR 0210 as it is and rely on the forced reload.
* Always do the full reload when a flat-count message names a held key.
* Mark each key installed outside the poll, and do the full reload only when the newest key is marked (chosen).

## Decision Outcome

Chosen option: the third.

A key that `reloadSender` or `learn` installs or changes outside the poll is marked, and each mark takes the next generation from a
counter kept by the endpoint. In a flat-count step, when the newest message's key is marked, the one-message step returns an error
and the poll does the full reload, as for any other count it cannot explain. ADR 0210's rule is otherwise unchanged: a held key
that is not marked is still a replacement.

A full load records the marked keys with their generations before it reads the directory. After it fully succeeded (every record
installed, no read failed), it clears a key only when that key's generation is still the one it recorded. A load that returns an
error or a partial load clears nothing. A key marked again during the load keeps its newer generation and stays marked.

### Confirmation

* `internal/endpoint/directory_learned_outside_test.go`: `TestLoadDirectoryNewestLearnedOutsideKeyIsNotAReplacement`,
  `TestLoadDirectoryNewestKeyLearnedByLearnIsNotAReplacement`, `TestLoadDirectoryNewestReplacesAKeyFromTheFullLoad`,
  `TestLoadDirectoryPartialLoadKeepsLearnedOutsideMarkers` and `TestLoadDirectoryKeepsAKeyMarkedAgainDuringTheLoad`.

### Consequences

* Good, because a removed record cannot stay trusted behind a flat count that a learned key balanced.
* Good, because the mark is not lost by a load that raced with the install.
* Bad, because a write to a key that sender lookup just learned costs one extra full reload.
* Neutral, because every other write keeps ADR 0210's two-request cost.

## Pros and Cons of the Options

### Keep ADR 0210 and rely on the forced reload

* Good, because no code changes.
* Bad, because a removed record stays trusted until the forced reload.

### Always do the full reload on a flat count with a held key

* Good, because it is simple and safe.
* Bad, because it takes away most of the saving ADR 0210 made, since most writes change a held key.

### Mark keys installed outside the poll

* Good, because the full reload runs only in the case that is not explained.
* Good, because a generation keeps a load from clearing a newer mark.
* Bad, because the endpoint carries one more map and a counter.

## More Information

* `internal/endpoint/directory.go`, `markLearnedOutside`, `loadDirectory`, `loadDirectoryNewest`; `internal/endpoint/endpoint.go`,
  `learnedOutside` and `learnGen`.
* Issue #2086.
