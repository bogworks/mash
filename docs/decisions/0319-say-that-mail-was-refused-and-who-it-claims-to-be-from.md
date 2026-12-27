---
status: accepted
date: 2026-12-27
decision-makers: mash maintainers
---

# Say that mail was refused, and who it claims to be from

## Context and Problem Statement

Mail whose sender cannot be verified is refused. Nothing told the reader: not the session, not `mash status`, and the
inbox row showed the sender as `?`. After a `mashctl endpoint reissue`, mail signed with the old key and not yet read is
refused this way ([#3223](https://github.com/bogworks/mash/issues/3223)). What should be said, given that the sender of
refused mail is not proven and anyone who can send can write any name?

## Decision Drivers

* A person must learn that mail they expect did not arrive, and whom to ask.
* A claimed name must never read as a proven one, and text a sender wrote must not reach the session.
* A sender must not be able to make a session act, or be interrupted, at will.

## Considered Options

* Say counts only, with no name.
* Name the claimed sender, marked as a claim.
* Name it and wake an idle session.

## Decision Outcome

Chosen option: "Name the claimed sender, marked as a claim".

* The name is shown as `says: ADDRESS` or "they say they are from", only when it has the form of an address
  (`owner.group.name`), cleaned and cut. No other text of the message is shown, and nothing for mail refused for its
  header.
* The notice does not wake an idle session. It comes with the next hook run, at most once in 10 minutes.
  `mash status` shows the count meanwhile.
* Forged mail is dropped and recorded nowhere, so it is in no count.
* `mash status` counts only the refused mail of the last 7 days.
* Mail removed unread is in `mash status` too. The server keeps no time for it, and its number is a lower bound since
  the inbox was made that reading never lowers. So `serve` records, in a third file, the number it has seen and when
  it saw it rise (it looks at start and then hourly), and 7 days later takes that number as told. `status` only reads
  the file: it shows what is above the told number, and the whole number when the file is missing, damaged or of
  another inbox. `--detail` shows the number since the inbox was made.

### Consequences

* Good, because a reissue no longer loses mail without a word.
* Bad, because anyone who can send to an endpoint can put any address in the claim.
* Bad, because a session that stays idle is not told until it runs again.
* Bad, because the 7 days for removed mail run from when `serve` saw it, not from when it was removed, and start again
  for all of the untold number each time it rises.
* Bad, because the lower bound can fall when mail is delivered again. `serve` lowers the told number to it when it
  looks, so only loss that comes before that look can go untold.
* Bad, because a message refused after a higher-numbered one was already announced gets no notice. It is still counted
  by `mash status` and stands in the inbox.

### Confirmation

`cmd/mash/refused_told_test.go` and `cmd/mash/lost_told_test.go`.

## Pros and Cons of the Options

### Say counts only, with no name

* Good, because nothing a sender wrote is shown.
* Bad, because the reader cannot tell whom to ask.

### Name it and wake an idle session

* Good, because the reader hears at once.
* Bad, because anyone who can send could start a session's turn at will.

## More Information

Three new files in the endpoint's state folder, `refused-senders`, `refused-told` and `lost-told`; an older mash
ignores them. Nothing
on the wire changes. Issues [#3098](https://github.com/bogworks/mash/issues/3098) and
[#3223](https://github.com/bogworks/mash/issues/3223).
