---
status: accepted
date: 2026-12-09
decision-makers: mash maintainer, through contract mash-mail-mode r3 (go given on 9 Dec 2026 without review)
---

# mash-mail is a separate diagnostic program on the endpoint library

## Context and Problem Statement

A person on mash has only one-shot `mash inbox`, `read` and `send`, and no mail that appears by itself. Contract
`contracts/interactive-mail-mode.md` (r3) asks for a basic interactive mail mode in the feel of `mailx`, as the person's
own session on the mailbox. How is it built, and how is it shipped?

## Decision Drivers

* Basic and throwaway: no new server mechanism, no new storage format, no change to `mash`.
* New mail must reach it as it reaches a Claude session: same lease, same delivery, same ack.
* mash has no MCP client and no MCP SDK (`go.mod`).

## Considered Options

* A separate program, `cmd/mash-mail`, on the endpoint library (`endpoint.Open` and `Run`) (chosen).
* A separate program that spawns `mash serve` and speaks MCP over stdio.
* A `mash mail` subcommand.

## Decision Outcome

Chosen option: the first. It takes the lease as `mash serve` does and receives mail through `Run` with its own
`Deliverer`, which returns only after the terminal write, so mash acks after display. The interactive half
(`internal/mailmode`) talks only to a small `Mailbox` interface, so a later interface can replace it. It sets
`endpoint.OurSession` to an empty identity so a name held by a live session is refused, never taken from it (the library still reclaims the name of a holder whose process is gone, as `mash serve` does). `mash` and its public
verbs are unchanged. The interactive half also uses three small additions to the `Mailbox` interface beyond contract
REQ-002 (`ValidKind`, `Waiting` and `Failed`): a bad kind is caught before the body is typed, mail waiting at start is
shown before the first prompt, and a failed `Run` ends the loop with a line saying so. The `Deliverer` waits at most 20 s
for the person to take a batch, because the consumer's ack wait is 30 s and nothing extends it on this path: after that
it retracts the batch (the loop drops a retracted batch unseen, so it cannot be shown or acked twice) and returns an
error, so mash naks it and offers it again when the person is back at the prompt. A send checks that the lease is still
held and, if not, ends the program with the same line.

The adapter imports `internal/endpoint`, `internal/config` and `internal/render`, and also `internal/kind`,
`internal/cmdcore` and `internal/cmdcore/cmds` so that the send kind check, retagging and receipt are mash's own words,
not copies. It also imports `internal/sap` (the dotted form of a relay origin, as `mash read` shows it) and
`internal/cliframe` (the type of mash's own errors, so a hint is shown on its own line). No NATS package is imported directly; an import test (`cmd/mash-mail/imports_test.go`) enforces that.

### Consequences

* Good, because it needs no new dependency and no change to `mash`.
* Good, because a person's mailbox and a Claude session cannot both hold it: mail is never split.
* Bad, because the adapter follows the library's internals; it is meant to be thrown away.

### Confirmation

`TestE2E001` in `scripts/mailmodee2e` (build tag `e2e`, run in a container), the import test, and the parser, width and
loop tests in `internal/mailmode`.

## Pros and Cons of the Options

### A separate program on the endpoint library

* Good, because it is the same lease, wake and ack as `mash serve`, with no new client or dependency.
* Bad, because it follows the library's internals.

### A separate program that spawns `mash serve` over MCP

* Good, because it uses only the public tool surface.
* Bad, because mash has no MCP client or SDK, and a session with no hooks is proven hookless only after two tool calls
  12 s apart, before a read counts as delivered.

### A `mash mail` subcommand

* Bad, because a throwaway would sit in the public verb list.

## More Information

Contract `contracts/interactive-mail-mode.md` (PR #2448). Release packaging of the third binary is a separate change.
