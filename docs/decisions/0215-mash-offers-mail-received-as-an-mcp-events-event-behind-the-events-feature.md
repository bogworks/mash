---
status: accepted
date: 2026-12-02
decision-makers: Randy Bias (mash maintainer; ruling of 2 Dec 2026, option A of the Events spike, relayed by the planner and the mash lead)
---

# mash offers mail.received as an MCP Events event behind the events feature

Amends: ADR-0023

## Context and Problem Statement

The MCP Events extension (SEP-3415, revision 2026-07-28 and later) lets a server tell a client about things that
happened, by `events/poll` (the client asks) and `events/stream` (the server pushes). Mail is such a thing. mash today
reaches a session with hooks and, for Claude Code, the experimental `claude/channel` notification, and
[ADR 0023](0023-own-minimal-mcp-server-with-pinned-revisions.md) answers `server/discover` with "method not found" so
that Claude Code stays on the older handshake where the channel works. A spike (2 Dec 2026) showed that one mash
process can serve both, that no client wakes a session on an event yet, and that turning the modern handshake on for
Claude Code would lose the channel wake. Randy chose option A of that spike: one server, Events offered only when asked
for, off by default.

## Decision Drivers

* Claude Code users keep today's handshake, hooks and channel, unchanged.
* A client that speaks Events can read mail without hooks.
* Mail must stay as safe as it is today: the trust label and the quoting of a body are data the client receives.
* No SAP Go SDK divergence and no protocol change.

## Considered Options

* A. One server; `server/discover` and `events/*` answered only when the `events` feature is on (default off).
* B. A second, read-only process for Events.
* C. Decide by client name.
* D. Wait for a client that wakes a session on an event.

## Decision Outcome

Chosen: A, as the `events` feature of [ADR 0214](0214-experimental-features-are-switched-on-by-a-flag-a-variable-or-a-config-key.md).

With the feature off, nothing changes: `server/discover` is still "method not found" and `events/*` are unknown
methods. With it on:

* `server/discover` advertises the extension `io.modelcontextprotocol/events`, with the `ttlMs` (0) and `cacheScope`
  ("private", the reply carries this endpoint's own instructions) that the schema requires, without which a client
  such as Codex cannot parse the reply and stays unconnected (#2166), and `events/list`, `events/poll` and
  `events/stream` serve one event type, `mail.received`, delivery `poll` and `push`. `events/stream` re-reads the inbox
  every 500 ms; it ends with an error when the session no longer holds the endpoint or three reads in a row fail, and the
  client subscribes again.
* An event is one stored message: `number`, `from`, `trust` (the same labels as the hooks), `kind`, `urgent`,
  `reply_to`, `at`, `preview` and `body_quoted`, the body with every line prefixed `> ` as the hooks show it.
* The cursor is `s1:<created>:<seq>`: the inbox stream's creation time (unix nanoseconds, its identity) and the last inbox number delivered. An event's
  `eventId` is `<stream>:<created>:<seq>`, so a recreated inbox never repeats one. A null
  cursor starts from now. A cursor below the stream's first message, or from a different stream (one recreated), is
  answered `truncated: true` with a fresh cursor at the end (on a stream, `notifications/events/active` with
  `truncated: true` comes before any surviving event whenever something was lost); the client re-reads the inbox with the `inbox` tool.
* Polling and streaming only read. They never acknowledge a message or change what mash counts as new, so the hooks
  still show the mail.
* Only `events/*` and discover are added. The modern handshake is not implemented for the rest of the server: a client
  that needs `tools/*` on the modern era is out of scope for now.
* Not built: prompts as events, a webhook, and anything for a client that wakes a session; Claude Code, Codex and Pi
  have no events client today.

### Consequences

* Good, because Claude Code users are untouched while the feature is off, and the channel and hooks are not removed.
* Good, because a program using an Events client SDK can follow mail with a cursor and no hooks.
* Neutral, because the first cut serves only the events methods on the modern handshake.
* Bad, because turning the feature on for a Claude Code session may lose the channel wake, as the spike found; it is
  for clients that consume events.
* Bad, because the stream re-reads the inbox twice a second while a stream is open.

### Confirmation

`internal/mcp/events_test.go`: with the feature off, discover is "method not found" and `events/poll` is an unknown
method, and the legacy `initialize` reply is identical on and off; with it on, discover, list, poll (cursor, no ack),
truncation on an old cursor and on a different stream, and a body with a fake header line stays quoted.

## Pros and Cons of the Options

### A. One server, feature on request

* Good, because it is reversible and changes nothing by default.
* Bad, because the client that matters most today cannot use it.

### B. A second process

* Good, because the channel stays on the legacy process.
* Bad, because every harness's settings need a second entry and each session holds a second connection.

### C. Decide by client name

* Bad, because it puts a client's name in the handshake and breaks when the client changes.

### D. Wait

* Good, because nothing is built before a client uses it.
* Bad, because there is nothing to test a client against.

## More Information

* Spike findings: sections 1, 2 and 6 of the 2 Dec 2026 MCP Events spike.
* Amends [ADR 0023](0023-own-minimal-mcp-server-with-pinned-revisions.md) only for the `events` feature: discover is
  answered when it is on.
