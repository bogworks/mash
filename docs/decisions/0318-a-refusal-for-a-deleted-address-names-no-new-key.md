---
status: accepted
date: 2026-12-27
decision-makers: the mash maintainers
---

# A refusal of a key for a deleted address names no new key

Amends: ADR-0297, ADR-0311, ADR-0314

## Context and Problem Statement

A deleted address cannot be used again. Some refusals of a key, or of a full issue record, for such an address still
had a hint with `mash key create`, `mashctl endpoint reissue` or `mashctl init`, or with a `create` after a move.
[ADR 0297](0297-an-output-is-locked-and-a-pending-file-is-removed-only-when-the-output-holds-its-key.md) says that a
refusal of the `--public-key` key says to make another key, and
[ADR 0314](0314-two-statements-of-adr-0297-are-corrected.md) lists hints of a full record that make a new key.
Neither says what holds for a deleted address.

## Decision Drivers

* A hint that is followed leads somewhere.
* A file that may hold the only copy of a seed is not removed.
* No new mechanism and no new flag.

## Considered Options

* A. For a deleted address, the hint only moves the file aside.
* B. Keep the hints, and let the next command refuse.

## Decision Outcome

Chosen: A.

1. After a refusal of a key, or of a full issue record, no hint for a deleted address names a new key, a `create` or a
   `reissue`, nor any other command that would make the address usable. The hint only moves `PATH.pending` aside with
   `mv -n`, and there is no hint when there is no such file. The message says that the address was deleted and cannot be
   used again.
2. This holds where ADR 0297 has no hint too (a damaged, incomplete or full issue record): the file is moved.
3. It holds for `renew` when the address is deleted while it runs: its refusal of a revoked key has no hint.
4. Where the directory cannot be read, mash cannot know that the address was deleted, and the hint may stay as it is for
   any other address.

Other refusals are not covered: a file that is already there, creds that do not match, or a clock that is behind.

It also amends [ADR 0311](0311-a-pending-file-stays-when-the-output-does-not-read-back-and-a-refused-keys-marker-is-moved-aside.md),
which has the same command run again after an output that does not read back. Where `PATH.pending` is gone by then, that
command cannot finish, and the hint is another one:

* after a `create` that made its own key: `mashctl endpoint reissue`, since the seed is gone;
* after a `reissue --public-key`: `mashctl endpoint create` with the same address, `--out` and `--public-key`, since the
  directory already names the key.

The rest of ADR 0297, ADR 0311 and ADR 0314 stays.

### Consequences

* Good, because no hint leads to a second refusal of the same address.
* Good, because the reason is said where the person reads it.
* Bad, because a refusal reads whether the address was deleted, one more read of the directory.

### Confirmation

Tests in `cmd/mashctl`.

## Pros and Cons of the Options

### B. Keep the hints

* Good, because no code changes.
* Bad, because the person makes a key, or runs a command, for an address that no run can use.

## More Information

Issue #3191.
