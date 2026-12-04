---
status: proposed
date: 2026-12-04
decision-makers: Randy Bias (mash maintainer)
---

# A replay copy serve dropped is not mail serve kept

Amends: ADR-0224

## Context and Problem Statement

[ADR 0224](0224-a-shell-shows-mail-serve-judged-and-kept-after-its-signer-leaves-the-directory.md) lets `mash read`
and `mash inbox` show an unknown-signer message whose signer has left the directory when serve judged and kept it: it
is not in the refused list, it is above `judged-since`, and it is at or below the inbox consumer's ack floor. Serve
also acknowledges, without showing it, a signed copy of mail it already showed that is stored at another sequence (a
replay). Such a copy is under the ack floor and not in the refused list, so after its signer is deleted a shell shows
it as kept (issue #2186). How does a shell tell a copy serve dropped from mail serve kept?

## Decision Drivers

* A shell shows only what serve actually kept.
* A message serve dropped must stay hidden, even if recording it fails or the state comes from an older serve.
* No network cost for a read that never needs it.

## Considered Options

* A third state file listing the copies serve dropped
* A file listing every sequence serve delivered
* Leave it: the copy repeats a body already delivered once

## Decision Outcome

Chosen option: "A third state file listing the copies serve dropped".

* **The file.** `dropped-duplicate.seqs`, in the spool directory beside `refused-unverified.seqs`, in the same format
  (the stream identity, then one sequence per line, pruned the same way). Serve writes a copy's sequence before it
  acknowledges the copy; when the write fails, the copy is left unacknowledged. A redelivery of a sequence already
  shown is not a copy and is not listed.
* **The check.** A message listed there is not judged and kept. A missing, damaged or other-stream file vouches for
  nothing.
* **Older state.** Serve creates the file when it starts. A state directory an older serve left has a refused list
  and no such file; serve then raises `judged-since` to the stream's last sequence, since an older serve may have
  acknowledged copies out of order above the ack floor, so all mail stored before the upgrade stays hidden, as ADR 0224
  does for a refused list with no `judged-since`.

### Consequences

* Good, because a dropped copy stays hidden after its signer leaves.
* Good, because it reuses the format and writer of the files beside it.
* Bad, because all mail stored before the upgrade stays hidden after its signer leaves, even when serve kept it.
* Bad, because a copy whose record cannot be written is redelivered until the state directory is fixed.

### Confirmation

Tests in `internal/endpoint` (`dropped_duplicate_test.go`): a replay copy is acknowledged, listed and hidden after its
signer is deleted while the original is shown; a same-sequence redelivery is not listed and a failed record leaves the
copy unacknowledged; a damaged, missing or other-stream file vouches for nothing; a state directory with no file gets
the floor raised at start.

## Pros and Cons of the Options

### A third state file listing the copies serve dropped

* Good, because it lists only the rare case, so the file stays small.
* Bad, because it is one more file to keep consistent with the stream.

### A file listing every sequence serve delivered

* Good, because it is a direct record of what was kept.
* Bad, because it grows with every message, and every delivery would wait for a write.

### Leave it

* Good, because nothing changes.
* Bad, because a shell shows a message serve never showed, against what ADR 0224 promises.

## More Information

Issue #2186 records the case; ADR 0224 the judged-and-kept rule.
