---
status: accepted
date: 2026-12-27
decision-makers: the mash maintainers
---

# Serve records which mail it judged itself

Amends: ADR-0224

## Context and Problem Statement

`mash read` and `mash inbox` show a message whose sender has left the directory when `mash serve` judged it and did not
refuse it ([ADR 0224](0224-a-shell-shows-mail-serve-judged-and-kept-after-its-signer-leaves-the-directory.md)). They take a
message for judged when it is above the number in the file `judged-since` and at or below the consumer's ack floor. That
rested on one fact: only serve acknowledges.

A program that receives mail with the Go package now acknowledges too. It keeps no list of refused mail (ADR 0306). A
message that it refused and acknowledged is in no list and below the ack floor, so the commands took it for one that
serve had kept, and showed it (issue #3203). How do the commands know which mail serve judged?

## Decision Drivers

* A refused message is not shown, whoever refused it. The one exception is a message that serve had judged before and
  not refused.
* Mail that serve kept stays readable after its sender was deleted.
* When something was not recorded, mail may be hidden but never shown by mistake.
* No change on the wire, no new command or setting, and version 0.6.6 can still read the file.

## Considered Options

* A. Serve records up to which number it judged, and which stretches it judged before.
* B. The package keeps a list of the mail it refused.
* C. The package leaves refused mail unacknowledged.

## Decision Outcome

Chosen option: A. The file `judged-since` gets more lines:

* `<stream id> <from>`: the first line, as before. Version 0.6.6 reads only this one.
* `judged <to>`: serve itself judged the mail above `<from>` up to `<to>`.
* `judged <from> <to>`: an earlier stretch that serve judged, at most 32 of them. The oldest goes first.

A message counts as judged by serve when its number lies in one of the stretches and, as before, at or below the ack
floor. A file that has only the first line comes from version 0.6.6 and is read as before. A file that this version makes
starts with nothing judged.

Only `mash serve` writes the lines:

* `<to>` rises before a judged message is acknowledged or handed on. A message that serve could not judge yet keeps `<to>`
  below it.
* When serve starts and the server has handed out mail above `<to>`, somebody else received it. The present stretch
  becomes an earlier one, and a new one starts at the highest number handed out.
* The same can happen while serve runs: it loses its name in an outage, a program receives, and serve takes the name
  back. The server counts its deliveries one by one, so serve sees that one is missing. `<to>` then stays where it is
  until a message above all known numbers is delivered for the first time. The new stretch starts right below it.
* Judged means that serve verified the message, or took it because `accept_unverified` was on, also when serve stopped
  before it handed the message on. When its sender then leaves the directory and a program refuses it, the commands
  still show it.
* When the list of refused or dropped mail was lost, no stretch before that point counts any more.

A line that cannot be read means "not judged". The file is replaced as a whole and not synced to the disk for each
message.

### Consequences

* Good, because mail that a program refused is not shown by `mash read` and `mash inbox`.
* Good, because the answer no longer depends on who else acknowledges.
* Bad, because serve replaces a small file for each message it judges.
* Bad, because a last write that was lost, or a file that could not be written, hides the mail concerned once its sender
  has left the directory. The mail itself is delivered as before.
* Bad, because mail that a program received and kept is not shown by the commands after its sender has left: nobody
  recorded that it was kept. The same holds for mail that a program gave back unconfirmed and serve then took: its
  number is below the start of the new stretch.
* Bad, because a delivery to serve that was lost on the way looks the same, so that one message is hidden after its
  sender has left, although serve judged it later.
* Bad, because a file of version 0.6.6 does not say up to where serve judged. When a program receives between the last
  run of serve 0.6.6 and the first run of the new one, the commands can show, as `[unknown-signer]`, mail that the
  program refused. The first run of the new serve closes this window, but mail refused in it stays readable for as long
  as the mailbox holds it. Not trusting the old file would hide mail that everybody can read today.
* Bad, because a message that serve could not judge and that then leaves the mailbox keeps `<to>` below it until serve
  starts again. Mail that serve judged meanwhile is hidden once its sender has left.

### Confirmation

* `internal/endpoint/judged_test.go`, with a test that reads the file as version 0.6.6 does.

## Pros and Cons of the Options

### A. Serve records what it judged

* Good, because who judges is also who records, and a lost record only hides.
* Bad, because it costs a write for each message.

### B. The package lists what it refused

* Good, because serve stays as it is.
* Bad, because the package writes no files (ADR 0306), and its program may run on another machine than the commands.

### C. The package leaves refused mail unacknowledged

* Good, because the ack floor would stay below it.
* Bad, because the server sends the message again and again, and it takes one of the 1000 places for unconfirmed mail.

## More Information

* Issue #3203; ADR 0224 (what the commands show), ADR 0227 (dropped mail), ADR 0306 (the package writes no files).
* A correction to [ADR 0312](0312-the-package-installs-a-renewed-credential.md), which says that the program and mash's
  commands cannot write the credentials file at the same time. That holds for `mash serve`, `mashctl endpoint reissue`
  into its usual place and `mashctl endpoint renew`. `mash join --replace` and `mashctl endpoint reissue --out` do not
  take the file's lock: do not run them while a program that uses the same file is receiving mail.
