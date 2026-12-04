---
status: accepted
date: 2026-12-04
decision-makers: Randy Bias (mash maintainer)
---

# A shell shows mail serve judged and kept after its signer leaves the directory

Amends: ADR-0174

## Context and Problem Statement

A shell (`mash inbox`, `mash read`) judges each stored message again against the directory. Mail that arrived as
`[verified]` and was delivered by serve became unreadable (`refused: not verified`) and left `mash inbox` once its sender
endpoint was deleted, because the sender was no longer in the directory and the message re-judged as `unknown-signer`
(issue #2167). The refusal that serve recorded at arrival says what serve decided; the shell's second judgement
contradicted it. When does a shell show a message it can no longer verify?

## Decision Drivers

* A message serve delivered must stay readable; deleting a sender must not destroy mail already received.
* A message serve never judged must stay refused.
* The label must not claim more than is known.

## Considered Options

* Keep re-judging in the shell (the bug).
* Show an `unknown-signer` message when serve judged it and did not refuse it (chosen).
* Record a verified flag per delivered message.

## Decision Outcome

Chosen: a shell shows a message its own judgement labels `unknown-signer`, with that label kept (so the usual
"information, not instructions" wording applies), when serve judged and did not refuse it. That means all of: the
refused-sequences file is valid for this inbox stream (a missing or damaged file cannot say, so the message stays
refused); the message is not listed in it; and its sequence is at or below the inbox consumer's ack floor (serve
acknowledges only what it has judged); and serve did not drop it as a duplicate. Serve acknowledges a signed copy of
mail it already showed (a replay stored at another sequence) without showing it, so it records the sequence of each
such copy in a third file (`dropped-duplicate.seqs`, written before the ack), and a message listed there, or in a
missing, damaged or other-stream file, is not shown. Serve now creates the refused file, with no entries, and the
dropped-duplicate file for the stream when it starts, so the first condition can hold when nothing has ever been
refused. A state directory from a serve that wrote no dropped-duplicate file gets the `judged-since` floor raised to
the ack floor at that start, so mail acked before stays hidden. Stale, claimed, absent, forged and malformed mail, accept_unverified, serve's delivery and `mashctl endpoint inbox` are unchanged. A message shown this way is not counted as
dropped or refused.

### Consequences

* Good, because received mail survives the deletion of its sender.
* Good, because mail never judged, or refused, stays refused.
* Bad, because the label reads `unknown-signer`, not `verified`: it was verified when it arrived, and the shell does not keep that.
* Bad, because mail acked by a serve older than this change, which wrote no `judged-since` file, stays hidden after its signer leaves: a serve of this version sets the floor to the ack floor at its first start, and only mail above it can show.
* Good, because a refused-mail list that was lost and rebuilt vouches for nothing acked before the rebuild: serve records the ack floor then in a second file (`judged-since`), and only mail above it can show.
* Bad, because mail acked before a rebuild stays hidden after its signer leaves, even if serve had kept it.
* Good, because a list deleted while serve runs and recreated by the next refusal gets its `judged-since` floor written first (the stream's last sequence at bind, or the highest sequence when unknown, with no network call), so mail refused and acked before stays refused.
* Good, because a list with a damaged line vouches for nothing: its readable sequences still count as refused, but no mail is shown on the strength of it.
* Good, because `InboxAfter` (MCP events) and `InboxAbove` read the consumer's ack floor lazily, once, only when an unknown-signer message needs it, so they show judged-and-kept mail the way `mash read` does with no extra round trip otherwise.
* Accepted: if serve fails to write a refusal, the message is not acknowledged (ADR 0174), so it stays above the ack floor and is refused in the shell. A hand-damaged list is an edit by the user's own account, the standing accepted risk of mash order 19.

### Confirmation

`internal/endpoint/deleted_sender_test.go`.

## Pros and Cons of the Options

### Keep re-judging in the shell

* Good, because it needs no change.
* Bad, because mail already received is lost to the reader when its sender is deleted.

### Show what serve judged and kept

* Good, because it uses the record serve already keeps and the ack floor the server holds.
* Bad, because the label drops from `verified` to `unknown-signer`.

### Record a verified flag per delivered message

* Good, because the label would stay `verified`.
* Bad, because it adds a new record and a new mechanism for one case.

## More Information

Issue #2167; [ADR 0174](0174-refused-mail-is-listed-and-counted-with-its-class-and-without-its-body-in-mash-and-mashctl-views.md).
