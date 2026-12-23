# Work contract: a basic interactive mail mode for people (a diagnostic tool)

| | |
|---|---|
| Standard | contract@0.4.0 |
| Contract id and revision | mash-mail-mode, revision 4 (r2 plus Randy's rulings of 9 Dec, lead mail #841, is r3; r3 plus the planner's call of 22 Dec on REQ-007's `N` is r4, listed for Randy with the 0.6.6 release) |
| Status | Go given by Randy on 9 Dec 2026 without his review: "I don't need to review the contract. This is a quick hack and I'm sure it will be fine. Just roll with it." |
| Herd | mash, lead `thebog.mash.lead` |
| Board card | planner mail #2304, relayed as #833, #834, #835, #841 |
| Writer | ctl lane; model family Claude |
| Critic | one Codex read (latest gpt-6 sol) after this revision; findings go on the pull request |
| Ratified by | not ratified; see Status |
| Charters and seam pages cited | `standing-orders/mash.md` (the lead's copy of 9 Dec), `docs/reference/mash-{inbox,read,send}.md` |
| Date | revision 3: 2026-12-09; revision 4: 2026-12-22 |

## 1. Intent

**Problem.** A person on mash has only `mash inbox`, `read` and `send`, one command at a time, and no mail that shows up
by itself. Randy wants to sit in his mailbox as `thebog.user.randyb` (duckboard approvals and results arrive as mail).

**Outcome.** A small separate program, `mash-mail`, in the classic `mailx` feel: a prompt, header lines, a number types a
message, and new mail appears by itself, as it does to a Claude session. It is the person's session on the mailbox. A
diagnostic tool, not a mash interface. Where mash differs from mailx, mash wins.

**Success.** Randy opens it, sees waiting mail, types it, replies, sends one, a mail arrives while it is open and is
shown with no command, he quits, and the next start shows only what arrived since. **Non-goals.** Delete (mash has none),
any scripting mode, e, s, pre, !, cd, aliases, folders, names or patterns in a list, a new server mechanism, a new
storage format. It will likely be thrown away.

## 2. Actors and journeys

- ACT-001: a person with a mash endpoint of their own, nothing above mash installed, at a terminal.
- JRN-001: open; waiting mail is announced; `38` types it; `r 38` answers; `m acme.dev.bob` sends; mail arrives; q.
- JRN-002: the endpoint is in use by another session, or the server is down: one line says so, exit 1.

## 3. Behavioral requirements

### REQ-001: a program of its own, on the endpoint library

- MUST: `cmd/mash-mail`, a separate binary; no change to `mash`, its help or any server configuration (it takes and refreshes its lease, sends and acks, as any session does). It opens the endpoint as
  `mash serve` does (`endpoint.Open`, `internal/endpoint/endpoint.go:578`, the same lease), lists with `ReadInbox` and
  reads with `ReadRef` and sends with `SendDetailed` (the calls `cmd/mash/cmdsvc.go:403,435,112` make), and takes new mail
  from `Endpoint.Run` (`endpoint.go:940`) with its own `Deliverer`. Its `--help` says it is a basic diagnostic tool.
- Pick, against the lead's lean (spawn `mash serve`, speak MCP over stdio): the library. Mash has no MCP client and no MCP
  SDK (`go.mod`; `internal/mcp/server.go` is hand-written), so a client would be new code and a new dependency; and a
  session with no hooks is "proven hookless" only after two tool calls 12 s apart with no hook run
  (`internal/endpoint/hookless.go:25-35,100-105`), and otherwise a read drains only a message a hook digest listed
  (`:152-167`); until then nothing is acked. The library is the same lease, the same wake
  and the same ack (`mail.go:1656`) with neither cost. It fronts the MCP tools in the sense that matters: one session,
  one lease, one delivery path. Separate program, not a subcommand: a throwaway stays out of the public verbs
  (`cmd/mash/main.go:65`).

### REQ-002: the seam

- MUST: the interactive part uses only `type Mailbox interface`, with `List(after int) ([]Header, error)`, `Read(n int)
  (Message, error)`, `Send(to, text, kind string, replyTo int) (Receipt, error)`, `ValidKind(kind string) error` (mash's
  own error for a kind it does not accept), `Waiting() bool` (mail is waiting to come through `Arrivals` now),
  `Arrivals() <-chan Batch` (the new-mail event), `Failed() <-chan error` (the reason, once, when mail can no longer be
  received) and `Close()`. A `Batch` is the headers, a `Done(error)` the terminal write reports to, and a `Take() bool`
  the loop calls right before it prints: false means the mailbox withdrew the batch (it stopped waiting and will offer
  the mail again), and the loop prints nothing. The `Deliverer` returns only after `Done`, so mash acks after display and
  a failed write is nak'd (`mail.go:1668-1681`); the wait is bounded (20 s, under the 30 s ack wait) so a person
  composing a reply does not see the same mail redelivered. A later interface replaces the interactive half alone.

### REQ-003: commands

- MUST: `h` headers (the last 20); a number, or `t N`, types a message; `n` the next; `r` and `R` reply; `m ADDRESS`
  sends; `q` (alias `x`) quits; `?` and `help`. A list is a number, a range (`2-4`) or several; omitted means the current
  message. Unknown: `? unknown command "z" (type ? for help)`. Ctrl-D quits.

### REQ-004: no delete

- Mash has no delete for a person: the inbox stream refuses delete and purge (`internal/store/store.go:138-139`); mail
  leaves only by age or size (`store.go:129-133`). So no `d`, no `u`, and nothing pretends there is.

### REQ-005: new mail by itself; delivered means announced

- MUST: mail waiting at start and mail arriving while open come through `Run`: the program prints one line, `New mail:`,
  then a header line for each message; mash then acks, and a failed write is nak'd and comes again (`mail.go:1656`). A
  delivered message stops being `new` in mash once its ack succeeds (a failed ack leaves it new and it comes again), as for a
  Claude session. Its body stays readable with `t N` until retention removes it (age or size, `store.go:129-136`). A second start shows only what arrived since, plus what mash still holds (undelivered).
- Chosen: at once, not at the next prompt. When idle at the prompt the lines are printed on a fresh line and the prompt is
  drawn again; a half-typed line stays in the terminal's own buffer and is still taken. While a message is being
  written nothing is printed; it is shown when the body ends. No editor, so no more is promised.

### REQ-006: two holders of one mailbox (verified)

- One live holder keeps the lease; mail is never split. A create that finds the key held fails (`endpoint.go:611-726`,
  `LeaseHeldError` at `:206`); only a dead holder on this machine, or an earlier serve of the same session
  (`samesession.go:35`), is taken over. Example: alice has a Claude session on `acme.dev.alice`. `mash-mail` as alice
  then prints `acme.dev.alice is in use by another session (host h1, pid 4121)` and exits 1: it never waits and never
  takes over. Started the other way round, the Claude session waits and retries every 10 s, its status saying
  `not ready: another session holds this endpoint` (`docs/faq.md:57`), until `mash-mail` quits (it gives the lease back)
  or dies (its lease lapses 90 s after its last refresh, sooner when a retry on the same machine finds the process gone, `samesession.go:57-68`).
- MUST: `mash-mail` is never taken for a session's own newer serve, which would take the lease (`samesession.go:35-53`,
  including the shared-parent fallback at `:40-52`): at start it sets the library's `OurSession` variable (`samesession.go:20`)
  to an identity with no parent and no session id, so `sameSession` is false and a held name is always refused. Tested with
  two launches from one shell and both orders against a Claude session.

### REQ-007: what is shown (mash's own facts, nothing renumbered)

- MUST: a header line: mash's own number (gaps stay), `>` the current one, `N` if it is undelivered, or arrived this run and not yet displayed,
  the sender (cut in the middle with `…` over 18 columns), the trust label as mash words it (never abbreviated, so an
  unverified sender cannot be missed), the kind (`!` after it when urgent), the time, the start of the message. A typed
  message adds the full sender, `Reply-to`, and the body quoted with `> `, as mash shows it. A refused entry and a
  credential delivery show what `mash inbox` shows, never a body.
- Amended 22 Dec 2026 (revision 4), the planner's call, listed for Randy with the 0.6.6 release: `N` was "undelivered or
  arrived this run", so a message stayed marked after it had been read (issue 2528). Only typing the message (`N`, `t`,
  `n`) displays it; `r` and `R` do not.

### REQ-008: replying and sending

- MUST: `r N` and `m ADDRESS` ask `Kind (task):`; Enter takes `task`. Then lines until a line with a single `.` or end of
  input; Ctrl-C twice abandons. `r` goes to the sender with `reply_to` N. No Subject: mash has none. It prints mash's line:
  `Mail sent (number 44 in acme.dev.bob's inbox)` for a default task; other kinds and short question replies
  take mash's own receipt variants and retagging (`cmd/mash/cmdsvc.go:106-112`), reused, not reworded.

### REQ-009: width and words

- MUST: no line passes 80 columns (mash order 18); words are mash's; no word of a layer above mash.

### Target output

```
$ mash-mail
mash-mail: a basic diagnostic tool for your mash mail. Type ? for help.
acme.dev.alice: 2 new messages
>N  38 acme.dev.bob      verified       task!     12-09 11:00 build is gre…
 N  41 acme.ops.ivan     verified       fyi       12-09 11:20 deploy done
? 38
Message 38
From:     acme.dev.bob
Sent:     2026-12-09 11:00 UTC
Kind:     task, urgent
Trust:    verified
> The build is green.
? r 38
Kind (task):
Message (end with . on a line of its own):
thanks
.
Mail sent (number 44 in acme.dev.bob's inbox)
? 
New mail:
 N  45 acme.dev.alice    verified       question  12-09 11:40 ready?
? q
```

Failure: `acme.dev.alice is in use by another session (host h1, pid 4121)` (exit 1).

### Where this is not mailx

| mailx | mash-mail, and why |
|---|---|
| `d` deletes | no delete: mash keeps mail until it ages out |
| numbers run 1..n | mash's own number, gaps kept: it names mail everywhere |
| Subject | none; the header shows the first words; `m` asks the kind |
| N means unread | `N` means undelivered, or arrived this run and not yet displayed; delivered means announced |
| new mail shows at the next command | it appears at once |
| `q` saves to mbox, `x` does not | `q` = `x`: nothing is saved; both release the mailbox |
| sender, date, size | full sender, trust label, kind, urgent, reply-to |
| `r` all, `R` sender | one sender: `r` = `R`; `r` sets reply-to |
| `e s pre ! cd f`, aliases | not built |

## 4. System boundaries

- BND-001: `mash-mail` imports `internal/endpoint`, `internal/config` and `internal/render` only, no NATS package of its
  own, and changes none of them. Approval to change: the lead. Enforcement: an import test that allows `internal/endpoint` and bars any direct import of a NATS package.
- Standing orders checked: `standing-orders/mash.md` of 9 Dec. Conflicts: none. A person with one local NATS can use it
  (order 1); no range, herd, lane or wrangler word anywhere.
- Preserve: `mash inbox`, `read`, `send`, the lease and the ack path, unchanged.

## 5. Invariants and constraints

- INV-001: it never takes a lease from a live holder and never acks a message it has not announced. (`Run` itself acks
  refused mail and duplicates without the callback, and applies credential deliveries, `mail.go:419-459,625-636`: kept as
  mash does for any session; a refused entry shows as `mash inbox` shows it.)
- INV-002: it deletes and purges nothing and changes no stream configuration; sends, lease and consumer acks are ordinary.

## 6. Acceptance contract

### AT-001: standalone, in a terminal

One local NATS and `mash-mail` alone, endpoint `acme.dev.alice`, nothing above mash: the output matches the target.

### Test coverage

- REQ-003: unit tests of the command and list parsers (number, range, several, omitted, unknown, EOF).
- REQ-007, REQ-009: a width test with the longest sender and every trust label. BND-001: the import test.
- REQ-006: a second `mash-mail` on a held name is refused and takes nothing (E2E-001). Not covered: the two orders
  against a live Claude session (read from the code, not run). Not covered: other mailx commands.

### E2E-001: read, answer, send, a mail arrives, quit, reopen

- Starting state: a throwaway container (`run --rm --init`), a real `nats-server`, `mash` and `mash-mail` built from the
  commit; alice (the person) and bob; bob has sent alice one message.
- Steps: a driver on pipes (a pseudo-terminal is not used) opens `mash-mail` as alice; it announces 1 new; `1` types it; `r 1`; `m acme.dev.bob`; bob
  sends a second message and it appears with no command typed; a second `mash-mail` as alice is refused; `q`; reopen.
- Expected: bob holds both of alice's messages, one with `reply_to` 1; the reopen shows no new mail and `h` lists both
  without `N`; no message was deleted or purged and no stream configuration changed. Where: a container the test makes and destroys.

### Verification and validation

- REQ-001..009: the tests and E2E-001. Validation: Randy uses it with duckboard for a day and says what got in the way.

## 7. Assumptions and open decisions

- Confirmed (Randy, 9 Dec): basic, mailx feel, "don't do delete", mail redisplays when new mail comes, like the MCP tool,
  "arguably it should front the MCP tool" (REQ-001).
- No open decision. Delegated to the herd: the name, widths, help wording.
- Needs approval: a change to the endpoint library (lead, then planner); any server mechanism.

## 8. Completion contract

- Required evidence: the tests, one E2E-001 run (revision, run id), a short ADR in the build PR (a new program, the
  library as its seam), one Codex read of this contract, one triaged review of the code.
- Release mechanics: built from `cmd/mash-mail`, shipped as a third per-platform binary beside `mash` and `mashctl` in the 0.6.4 release, not in the plugin. The release
  script change (an exception path): `scripts/buildrelease/main.go:29` and `internal/release` `BuildCmd` accept `mash-mail`;
  the release workflow's build, upload, SBOM and provenance steps (`.github/workflows/release.yml`) and the receipt roster (`scripts/releasecheck/receipts.go:132`) list it; its own small PR, labelled by the lead.
- Dates, work and waiting. Waiting: Randy's ratification of r3. Work: about two and a half days from ratification (r2 was
  two; the arrival path, the lease refusal and the longer E2E add half a day). Merged by Fri 11 Dec only if ratified by
  Thu 10 Dec midday, else Sat 12 Dec. The 0.6.4 candidate follows that evening or Saturday. It does not delay 0.6.3.
- Mac, once merged: `go install github.com/bogworks/mash/cmd/mash-mail@main` (public repo; Go 1.27.5 per `go.mod`). It
  needs no `mash` on the path, since it links the library, only the same config and credentials.
- Accept if: AT-001 and E2E-001 pass and `mash` is unchanged. Reject if: it takes a live lease, or deletes, purges or
  acknowledges anything it has not announced.

## Readiness

- Result: go given by Randy without review (see Status); Codex read done (r3). Ratified by: nobody.

## What the standard got wrong

Filled when the work closes.
