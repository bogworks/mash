---
status: accepted
date: 2026-12-27
decision-makers: the mash maintainers
---

# Three statements of ADR 0313 about judged mail are corrected

Amends: ADR-0313

## Context and Problem Statement

[ADR 0313](0313-serve-records-which-mail-it-judged-itself.md) says that a message counts as judged once `mash serve`
verified it. A message that may be a copy of an earlier one is verified before serve knows whether it is a copy. When
serve could not write down that it dropped the copy, and stopped, a program could receive and acknowledge the copy, and
`mash read` then showed it as mail that was kept ([#3210](https://github.com/bogworks/mash/issues/3210)). When does such
a message count as judged?

A review of ADR 0313 also found that it does not name every case in which a start of serve hides mail.

## Decision Drivers

* When something was not recorded, mail may be hidden but never shown by mistake.
* No new file, line or setting.
* An accepted record stays as it was accepted.

## Considered Options

* A. A message that may be a copy counts as judged once that is decided, and a dropped one once its drop is written.
* B. Serve asks for the list of dropped mail to be written before it verifies the next message.

## Decision Outcome

Chosen: A. Three statements of ADR 0313 now read:

* **Judged** means that serve verified the message, or took it because `accept_unverified` was on. When serve has seen
  the message's key before, it may be a copy. It then counts as judged only once serve has found that it is not one, or
  has written down that it dropped it. Until then it keeps `<to>` below it, as a message that serve could not judge does.
  A dropped copy can still count as judged without its drop being written, in two cases. Serve verified the message and
  could not deliver it, and before it tried again it delivered the other copy: what a stretch covers is not taken back.
  Or serve has forgotten the key, which it keeps for a limited time once it has seen many. If the write of the drop then
  fails and somebody else acknowledges the copy, `mash read` shows the mail twice once its sender has left.
  This stays: were every message to wait until it is delivered, one that is tried again would hold `<to>` back, and a
  start of serve at that moment would hide more good mail.
* **After somebody else received mail** while serve ran, `<to>` stays where it is until a message above all known numbers
  is delivered for the first time and counts as judged before the next one arrives. A message that may be a copy can be
  decided too late for that. Then a later message ends the wait.
* **A message that is not judged yet** keeps `<to>` below it, also when it stays in the mailbox. When serve starts again
  before it is judged, the new stretch begins at the highest number handed out. That message, and the mail after it that
  serve had judged and delivered before the new start, are in no stretch, also when the message is judged later. They are
  hidden once their sender has left the directory.

### Consequences

* Good, because a copy that serve dropped is not shown when its drop could not be written, but for the two cases above.
* Bad, because serve keeps the keys of recent mail a second time, in memory.
* Bad, because a drop that cannot be written holds `<to>` back, so a restart then hides more mail whose sender has left.

### Confirmation

`internal/endpoint/judged_copy_test.go`, with a test in which the write of the drop fails, and
`TestARestartWithAnUndecidedMessageHidesLaterMail` in `internal/endpoint/judged_test.go`.

## Pros and Cons of the Options

### A. Count it once it is decided

* Good, because a failure hides, and shows a copy only in the two cases above.
* Bad, because `<to>` can stay lower for a while.

### B. Write the drop before the next message is verified

* Good, because every verified message would count at once.
* Bad, because a disk that cannot be written would stop the delivery of all mail.

## More Information

Issue #3210.
