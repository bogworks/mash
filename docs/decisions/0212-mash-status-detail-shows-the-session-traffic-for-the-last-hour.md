---
status: accepted
date: 2026-12-01
decision-makers: Randy Bias (mash maintainer; decision 329, "candidate A as recommended")
---

# mash status --detail shows the session's traffic for the last hour

## Context and Problem Statement

Measuring idle traffic for the NATS usage page showed that an endpoint's cost to its server is real (about 3.1K messages
and 940 KB an hour when idle, [ADR 0211](0211-the-lease-read-runs-every-5-seconds-and-the-takeover-grace-is-10.md)),
and that a person has no way to see it. The NATS client library already counts, per connection, the messages and bytes in
and out; mash reads none of it. Decision 326 asked for simplified, high-level data. Decision 329 chose the smallest
candidate of the proposal: one line, the last hour.

## Decision Drivers

* A person should see what their session costs the server without a tool outside mash.
* No new NATS traffic and no extra request: the figures come from the connection's own counters.
* `mash status` keeps its one line; the extra is a `--detail` row (the detail rule of `spec/rules.json`).
* mashctl and mash stand apart: no server-side view, no new dependency.

## Considered Options

* A. One line, the last hour, in a session.
* B. The last hour and since start, with reconnects.
* C. In and out split, with since start.
* mashctl showing the connections of mash's users on a server (a second decision, not taken here).

## Decision Outcome

Chosen: A, as recommended. In a session, `mash status --detail` and the MCP `status` tool's detail view add one row after
the others, `traffic:        3.1K messages, 940 KB in the last hour`; before the session's mash has run an hour the row
says the real window (`412 messages, 120 KB in the last 7 min`). `mash status --detail --json` adds, under `session`, a
`traffic` object: `last_hour` (`in_msgs`, `out_msgs`, `in_bytes`, `out_bytes`), `window_s` (the seconds covered) and
`bytes_are_messages_only: true`. At a shell with no session there is no row and no object; `mash status` and mashctl are
unchanged.

Units: messages are the NATS messages in plus out on the endpoint's connection (3.1K and 1.2M, one decimal; a plain
integer under 1000). KB, MB and GB are 10^3, 10^6 and 10^9 bytes of the messages themselves (headers and content, as
the NATS client counts them): under 1 MB shows KB, under 1 GB shows MB. The row does not say what the bytes are; the
help text of `status` says it once, because the wire carries more (subjects, framing, keep-alives, TLS).

How: the session's mash samples the connection's `Stats()` at start and once a minute into a ring of 60 samples. The last
hour is the counters now minus the oldest sample no more than an hour old. A counter that reads lower than before (the
connection object was replaced) is a new base, so the totals keep growing. A shell on the session's machine reads the
figures from the hook record the session's mash already keeps in its mail folder (one more field, rewritten each
minute), so they are as old as the last sample.

### Confirmation

`internal/endpoint/traffic_test.go` (the ring: a window under an hour, a full ring, samples older than an hour dropped,
counter reset) and `internal/cmdcore/cmds/traffic_test.go` (the units and their boundaries, the wording of a short
window, the JSON shape, no row without a session).

### Consequences

* Good, because a person sees what a session costs, in one line, with no extra traffic.
* Good, because the JSON gives a program the separate figures.
* Neutral, because samples are a minute apart, so a window reads "the last hour" from 59 minutes on; `window_s` is exact.
* Neutral, because the shell's figures are up to a minute old, and the hook record is rewritten once a minute where it
  was rewritten only on a change.
* Bad, because byte figures count the messages themselves, not the protocol around them, and understate the wire by
  roughly 40% at idle; the help text says so.

## Pros and Cons of the Options

### B and C

* Good, because they show since-start totals, reconnects and the in/out split.
* Bad, because they make the output longer; decision 329 took the smallest candidate, and they can be added later.

### mashctl's view

* Good, because it shows every mash connection on a server.
* Bad, because it needs a request to the server's monitoring on each call, and the server keeps totals since connect, not
  per hour. It is a separate decision.

## More Information

* Decision 326 (the request) and decision 329 (candidate A).
* [ADR 0211](0211-the-lease-read-runs-every-5-seconds-and-the-takeover-grace-is-10.md): the idle cost this makes visible.
