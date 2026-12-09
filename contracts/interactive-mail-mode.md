# Work contract: a basic interactive mail mode for people (a diagnostic tool)

| | |
|---|---|
| Standard | contract@0.4.0 |
| Contract id and revision | mash-mail-mode, revision 2 (draft for the lead's check) |
| Status | Draft |
| Herd | mash, lead `thebog.mash.lead` |
| Board card | planner mail #2304, relayed as #833, #834, #835 |
| Writer | ctl lane; model family Claude |
| Critic | not yet: one Codex read after the lead's check; findings go beside this file |
| Ratified by | not yet (Randy, on the Review desk) |
| Charters and seam pages cited | `standing-orders/mash.md` (the lead's copy of 9 Dec), `docs/reference/mash-{inbox,read,send}.md` |
| Date | 2026-12-09 |

## 1. Intent

**Problem.** A person on mash can only use `mash inbox`, `read` and `send` one command at a time. Randy wants to sit in
his mailbox, as `thebog.user.randyb`, and see, read, answer and send mail (duckboard approvals and results arrive as
mail).

**Outcome.** A small separate program, `mash-mail`, in the classic `mailx` feel: a prompt, numbered header lines, a
number types a message. Think diagnostic tool, not a mash interface. Where mash differs from mailx, mash wins.

**Success.** Randy opens it, sees new mail, types it, replies, sends a new one, hides one for this run, quits, and reopens to find
mash's own state. Ships in 0.6.4 (see 8). **Non-goals.** Any non-interactive or scripting mode, e, s, pre, !, cd,
aliases, `.mailrc`, folders, names or patterns in a list, a new server mechanism, a new storage format, a fancy UI.
It will likely be thrown away.

## 2. Actors and journeys

- ACT-001: a person with a mash endpoint of their own (no Claude, nothing above mash), at a terminal.
- JRN-001: open, read the header lines, type one, reply (`r 41`), send a new one (`m acme.dev.bob`), quit.
- JRN-002: mash is down or the person is not signed in: one line says so and the program ends (exit 1).

## 3. Behavioral requirements

### REQ-001: it is a program of its own, and mash is unchanged

- Source: Derived (planner, lead; Randy: "don't overthink"). MUST: `cmd/mash-mail` is a separate binary that runs `mash
  inbox`, `mash read` and `mash send` with `--json` and nothing else; it passes the global options (`--endpoint`,
  `--config-dir`, ...) to them. No change to `cmd/mash`, to the public help or to any server record. Its `--help` says
  it is a basic diagnostic tool. Reason: a throwaway must not sit in `mash`'s public surface (the verb list at
  `cmd/mash/main.go:65`), and `cliSvc` is in package main (`cmd/mash/cmdsvc.go:206`), so a program cannot reuse it; the
  JSON commands are the stable, documented seam.
- Failure: `mash` missing on the path: "mash-mail needs the `mash` program on your path". Acceptance: AT-001.

### REQ-002: the one seam

- MUST: the interactive part talks only to `type Mailbox interface { List(after int) ([]Header, error); Read(n int)
  (Message, error); Send(to, text, kind string, replyTo int) (Receipt, error) }`, implemented by running the three
  commands. A later interface replaces the interactive part, or the implementation, alone. There is no Delete or
  MarkRead in it: mash has neither for a person (see REQ-004, REQ-006).

### REQ-003: commands (mailx letters, kept few)

- MUST: `h` headers; a number, or `t N`, types a message; `n` types the next; `d` hides; `u` unhides; `r` and `R`
  reply; `m ADDRESS` sends; `q` (alias `x`) quits; `?` and `help` help. A list is a number, a range (`2-4`) or several
  numbers; omitted means the current message. An unknown command answers `? unknown command "z" (type ? for help)`.
  No names or patterns. Ctrl-D at the prompt quits.

### REQ-004: what `d` really does (answers question 1)

- Today there is no delete for a person: an inbox stream refuses delete and purge (`internal/store/store.go:138-139`,
  `DenyDelete`, `DenyPurge`); a message leaves only by age or size limits (`store.go:129-133`, minimum age 1 h
  `store.go:105`). An ack (`store.go:149`) means "delivered to a session" and removes nothing.
- MUST: `d` hides the message from this run's headers and says so: `hidden until you quit; mash keeps the message`.
  `u` brings it back. `q` applies nothing. Reopening shows it again. Nothing is faked.

### REQ-005: opening it does not mark mail delivered (answers question 3)

- Only the serve process acks, and only while it holds the lease (`internal/endpoint/lease_fence.go:221`,
  `mail.go:1679`); the shell `mash read` never marks a message read (`cmd/mash/cmdsvc.go:523-524`, "at a shell it stays
  new"), and `mash inbox` only reads the lease (`cmdsvc.go:506-514`). So `mash-mail` never changes what a Claude session
  on the same mailbox is woken for. Consequence, stated plainly: for a person with no serve running, mail stays `new`
  after it is typed. `new` is mash's word for "not yet delivered to a session", not mailx's "unread". On the second start, with no serve
  running, he sees the same messages, still marked `N`: that is mash's state, not a bug.

### REQ-006: what is shown (mash's own facts, nothing renumbered)

- MUST: the header shows mash's own number (gaps stay: 38, 41), `>` the current one, `N` when new, the sender
  (cut in the middle with `…` if over 18 columns), the trust label as mash words it, the kind (`!` after it when
  urgent), the time, and the start of the message as mash's inbox gives it. A typed message shows the full sender, the
  time, kind, urgent, trust, `reply-to` (the number of mine it answers), new or waiting, and the body quoted with `> `,
  as mash shows it. The trust label is always shown and never abbreviated, so an unverified sender cannot be missed.
  A refused entry and a credential delivery show what `mash inbox` shows, never a body or a credential.

### REQ-007: replying and sending

- MUST: `r N` and `m ADDRESS` ask `Kind (task):`; Enter takes mash's default, `task`; a kind is one of mash's five.
  Then body lines until a line with a single `.` or end of input; Ctrl-C twice abandons. `r` sends to the sender with
  `--reply-to N`. No Subject: mash has no such field. It then prints mash's own line, `Mail sent (number 42 in
  acme.dev.bob's inbox)`.

### REQ-008: width and words

- MUST: no line passes 80 columns (mash order 18); words are mash's (endpoint, owner, trust label, kind). No word of a
  layer above mash.

### Target output

```
$ mash-mail
mash-mail: a basic diagnostic tool for your mash mail. Type ? for help.
thebog.user.randyb: 3 messages, 2 new
>N  38 acme.dev.bob      verified       task!     12-09 11:00 build is gre…
 N  41 acme.ops.ivan     unknown-signer fyi       12-09 11:20 deploy done
    43 acme.dev.alice    verified       question  12-09 11:40 ready?
? 38
Message 38
From:     acme.dev.bob
Sent:     2026-12-09 11:00 UTC
Kind:     task, urgent
Trust:    verified
State:    new
> The build is green.
? r 38
Kind (task):
Message (end with . on a line of its own):
thanks
.
Mail sent (number 44 in acme.dev.bob's inbox)
? d 41
hidden until you quit; mash keeps the message
? z
? unknown command "z" (type ? for help)
? q
```

Failure: `mash-mail: cannot reach the mash server; run `mash doctor`` (exit 1).

### Where this is not mailx

| mailx | mash-mail, and why |
|---|---|
| `d` deletes | mash keeps mail until it ages out; `d` only hides it for this run, and the next start shows it again |
| numbers run 1..n | mash's own number, gaps kept: it is how mail is named everywhere |
| Subject | none: the header shows the message's first words; `m` asks the kind |
| `q` saves to mbox, `x` does not | `q` and `x` are the same: nothing is saved or moved |
| N means unread | `new` means not delivered to a session; typing does not clear it |
| sender, date, lines/bytes | full sender, trust label, kind, urgent, reply-to |
| `r` all recipients, `R` sender | one sender: `r` = `R`; `r` sets reply-to |
| `e s pre ! cd f more`, aliases, folders | not built |

## 4. System boundaries

### BND-001: the mash commands

- Owned responsibility: `mash-mail` runs `mash inbox|read|send --json`. Prohibited: reading NATS, state files or keys
  itself; any new server record, stream, bucket or subject. Enforcement: a boundary test that the program imports
  no `internal/endpoint` or NATS package. Approval to change: the lead.

### What this component must not know

- Standing orders checked: `standing-orders/mash.md` as of 2026-12-09. Conflicts: none. No range, herd, lane or wrangler
  word in a flag, help or test (order 4); not homerange-shaped (order 1): a person with one local NATS can use it.

### Existing behavior to preserve

- `mash inbox`, `read`, `send` output and their `--json` shapes (they are the seam; a change is a change to this).

## 5. Invariants and constraints

- INV-001: opening, typing, hiding or quitting changes no stored message and no acknowledgement.
- NFR-001: every command costs one `mash` call or none; a header list is one `mash inbox --json` (limit as mash's own).

## 6. Acceptance contract

### AT-001: standalone, in a terminal

One local NATS and `mash` alone, an endpoint `acme.dev.alice`, nothing above mash installed. Open `mash-mail`; the
header lines match the target output; `5`, `r`, `m`, `d`, `u`, `q` behave as REQ-003 to REQ-007.

### Test coverage

- REQ-003, REQ-004: unit tests of the command parser and the list parser (number, range, several, omitted, unknown,
  EOF); `d` then `h` hides, `u` restores.
- REQ-006, REQ-008: a width test on header and typed lines with the longest sender and every trust label.
- BND-001: the import test. Not covered: mailx's other commands (not built).

### End-to-end scenarios

#### E2E-001: read, answer, send, hide, quit, reopen

- Starting state: a throwaway container, real `nats-server`, `mash` and `mash-mail` built from the commit; `alice`
  (the person) and `bob`; bob has sent alice two messages.
- Steps: a driver on a pseudo-terminal opens `mash-mail` as alice; sees 2 new; types 1; `r 1` with text; `m bob` a new
  one; `d 2`; `q`; reopens.
- Expected: bob holds both replies, the second with `reply-to` 1; reopening shows both messages again, not hidden, still
  `new`; no message was removed or acknowledged (INV-001). Where it runs: a `podman run --rm --init` container the test
  makes and destroys (no tmux on a host).

### Verification and validation

- REQ-001..008: the tests above and E2E-001. Validation: Randy uses it with duckboard for one day and says if the
  difference from mailx got in the way.

## 7. Assumptions and open decisions

- Confirmed: Randy's words (planner #2304, #835): basic, mailx feel, mash wins, one scenario, few tests, not a
  non-interactive mode.
- DEC-001 (Randy's, not blocking): does he want a lasting hide? Two costs: a local file of hidden numbers (a new
  storage format, and it goes stale when mail ages out) or a real delete in mash (a server mechanism, and the inbox
  stream refuses it today). Neither is in this cut. Default: hide for the run.
- Delegated to the herd: the program's name (`mash-mail`), the header widths, the wording of the help.
- Needs approval: any change to the three commands' `--json`; any server mechanism (lead, then planner).

## 8. Completion contract

- Required evidence: the tests and one E2E-001 run, with revision and run id; the build PR carries a short ADR (a new
  program, the seam); one Codex read of the contract and one triaged review of the code.
- Release mechanics: built from `cmd/mash-mail`, shipped in the 0.6.4 archive beside `mash`, not in the plugin.
  Release script change (an exception path, `scripts/release*`): `scripts/buildrelease/main.go:29` and
  `internal/release` `BuildCmd` accept `mash-mail` as a program (today `mash` or `mashctl`), the archive step and
  `scripts/releasecheck` list the second binary and its sum; that change is its own small PR the lead labels.
  Work and waiting: ratification could be tonight (waiting, Randy's). Build: about two days of work from
  ratification (a Sonnet build, one E2E, one triaged review), merged by Fri 11 Dec at the latest. Then only the gate run
  sits between merge and the 0.6.4 candidate: that evening or Saturday 12 Dec; the planner may move it. It does not
  delay 0.6.3.
- Run it at once, from main, on a Mac: `go install github.com/bogworks/mash/cmd/mash-mail@main` once merged. It needs
  Go 1.27.4 (`go.mod`) and a `mash` of 0.6.1 or later on the path (the `--json` of inbox, read, send; its version does
  not matter to `mash-mail`, which only runs it). The repository is public, so no sign-in is needed.
- Accept if: AT-001 and E2E-001 pass and nothing in `cmd/mash` changed. Reject if: it opens a NATS connection of its own
  or acknowledges, deletes or purges anything.

## Readiness

- Result: BLOCKED until the lead's check, one Codex read and Randy's ratification.
- Ratified by: not yet.

## What the standard got wrong

Filled when the work closes.
