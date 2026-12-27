---
status: accepted
date: 2026-12-27
decision-makers: the mash maintainers
---

# A pending file stays when the output does not read back, and a refused key's marker is moved aside

Amends: ADR-0297

## Context and Problem Statement

[ADR 0297](0297-an-output-is-locked-and-a-pending-file-is-removed-only-when-the-output-holds-its-key.md) keeps
`PATH.pending` while it may be needed, and gives every refusal that keeps it a hint that ends. Some cases did not
([#3191](https://github.com/bogworks/mash/issues/3191)). A run whose output did not read back holding its key could
report success. `reissue` did not treat the marker of a key the directory names as `create` does. Once it does, a run
with another key is sent back to the marked key, which never ends when that key is refused.

## Decision Drivers

* A seed that may be needed is not lost.
* A hint, followed as printed, reaches an end.
* Little code, and no new flag or file.

## Considered Options

* A. Say in the hint what to do with the file.
* B. Read the revocation and the issue record of the marked key before naming its reissue.

## Decision Outcome

Chosen: A.

* A run that wrote its output and cannot read it back holding its key exits 1, keeps `PATH.pending` and hints the same
  command.
* `create` and `reissue`, with and without `--public-key`, name the reissue that finishes the marker of a key the
  directory names.
* When the `--public-key` key itself is refused because it is revoked or its issue record has no room, and `PATH.pending`
  is its marker, the hint moves the marker aside with `mv -n` before it says to make a new key.
* `create --public-key` removes the marker of the rotation it finishes.
* `reissue` reads whether the supplied key is revoked again once it holds the locks.

### Consequences

* Good, because no hint leads back to the refusal it came from in these cases.
* Bad, because a `reissue --public-key` makes one more revocation read.
* Bad, because a moved marker leaves a file behind that the person removes.

### Confirmation

Tests in `cmd/mashctl`.

## Pros and Cons of the Options

### B. Read before naming the reissue

* Good, because the first hint would already be the right one.
* Bad, because it adds reads for a key the run was not given, and another way to fail.

## More Information

Issue #3191.

Two statements of ADR 0297 do not match the code. What holds:

* Its rule 2 lists four places where a refused run removes its `.pending` file after it recorded, sent or revoked
  something. There is one more: a `reissue --public-key` under a policy whose account write pushed nothing removes its
  marker, although the issue record of the new key is written.
* It says there is no hint with an issue record that is full past what `mashctl init` raises. That holds only for a key
  that the account revokes. A staged key that it does not revoke has a hint that moves the file aside.
