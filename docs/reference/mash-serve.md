Generated from spec/*.json by go run ./scripts/refgen. Do not edit.

# mash serve

Run as an MCP server, which is how an agent host such as Claude Code calls
mash's tools. Started by the host, not by hand.

Release: 0.6.1. Group: Integration.

Visible and documented for anyone wiring mash into an agent host other than
Claude Code.

## Usage

```text
mash serve [options]
```

## Options

| Option | Argument | Description | Environment |
| --- | --- | --- | --- |
| `--feature` | `<name>` | Turn on an experimental feature (repeatable). Known: events. Experimental: it may change or go away. Also MASH_FEATURES (comma list) and the config key "features". | MASH_FEATURES, or "features" |
| `--wake-count` | `<n>` | Wake the session when more than this many messages are waiting. Default 15; 0 turns it off. | MASH_WAKE_COUNT, or "wake_count" |
| `--wake-age` | `<duration>` | Wake the session when the oldest waiting message is older than this. Default 1h; 0 turns it off. | MASH_WAKE_AGE, or "wake_age" |
| `--accept-unverified` |  | Deliver mail that is not verified, with its trust label. Default: off; such mail is refused. | MASH_ACCEPT_UNVERIFIED, or "accept_unverified" |

The global options of `mash` also apply: see [mash](mash.md#global-options).

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | It worked. |
| 1 | It failed; one line on stderr says why. |
| 2 | The command line was wrong; nothing was attempted. |

## Output

### Started by an agent host

Stream: stdout. Exit code: 0.

```text
(speaks MCP on standard input and output; prints nothing for a person)
```

### Run by hand in a terminal

Stream: stderr. Exit code: 2.

```text
error: mash serve is started by an agent host, not by hand
hint: mash serve --help
```

### mash serve --help

Stream: stdout. Exit code: 0.

```text
Run as an MCP server, which is how an agent host such as Claude Code calls
mash's tools. Started by the host, not by hand.

Usage:
  mash serve [options]

Options:
  --feature <name>       Turn on an experimental feature (repeatable). Known:
                         events. Experimental: it may change or go away. Also
                         MASH_FEATURES (comma list) and the config key
                         "features".
  --wake-count <n>       Wake the session when more than this many messages are
                         waiting. Default 15; 0 turns it off.
  --wake-age <duration>  Wake the session when the oldest waiting message is
                         older than this. Default 1h; 0 turns it off.
  --accept-unverified    Deliver mail that is not verified, with its trust
                         label. Default: off; such mail is refused.
  --endpoint <address>   Which endpoint to act as, as owner.group.name. Always
                         needed: a session becomes an endpoint only because
                         someone chose that.
  --creds <path>         The creds file to sign in with. Default: <config
                         folder>/<address>.creds.
  --server <url>         The server address. May be given more than once.
  --ca <path>            The certificate authority's certificate, when the
                         server uses its own.
  --config-dir <path>    The configuration folder. Default: ~/.config/mash.
  -h, --help             Show help for the command.
```

## MCP tool

None. Integration. This is how an agent host runs mash; it is not something an
agent calls.

## Notes

Which endpoint. serve never picks an endpoint by itself, even when only one is
installed: it acts as the one named by --endpoint, MASH_ENDPOINT or the
configuration file, and with none named, or one that is not a valid address,
it still starts and offers only status, doctor and version, whose answer is
'no endpoint is chosen for this session' with the hint 'start the session with
MASH_ENDPOINT=&lt;address&gt;'. Otherwise every agent session on a machine
with one endpoint installed would become that endpoint by accident, and two
sessions would fight over it. Waking for a backlog. Whatever the kinds of the
messages, serve wakes the session when more than --wake-count are waiting or
the oldest has waited longer than --wake-age, at most once every 10 minutes
and not in the first 10 minutes after it starts. mash inbox says so on its
second line. Refusing unverified mail. Only mail whose trust is 'verified'
reaches the session, the inbox listing and mash read. Mail that is unsigned,
signed by an unknown key, claimed but unproven, or stale is dropped and
counted; mash doctor shows the count. The sender is not told.
--accept-unverified delivers it instead, labelled. A refused message is shown
at a shell too, as the views show it: mash inbox lists it as a row with the
state refused and its class, and counts it in the total and in the refused
count; mash status --detail and mash doctor count it by class; mash read on
its number says it was refused and why. Its sender and its text are never
shown. When serve refuses a message it writes one line to its log: 'refused
message 12 from acme.demo.x: not verified (absent)', where the address is the
one the message claims, with control characters escaped, and the word in
brackets is the trust label. What 'waiting' means for the wake: a message that
has arrived and has not yet reached the session. In a session that takes
delivery by channel alone, a message reaches it on arrival, so nothing waits
and the wake never fires; the wake exists for sessions where mail can pile up.
Experimental features. --feature &lt;name&gt; turns on an experimental feature
and may be repeated (--feature events --feature other, or --feature=events).
Without the flag, MASH_FEATURES (a comma list such as events) and then the
config key "features" (a JSON array of names, ["events"]) are read; the
highest of the three that sets any names supplies the whole list, and lists
are not merged. An empty value counts as not set. Names are trimmed and a name
given twice counts once. The only known feature is events (below). A name mash does not know is not an error: serve warns once on standard
error, 'warning: unknown feature "foo"; known: events', drops it and carries
on. A --feature with no name is a usage error (exit 2). The features that are
on, and where each was set, are listed by mash status and mash version in the
same session. A feature is experimental: it may change or go away.

### The events feature (experimental)

With the events feature on, mash's MCP server also answers server/discover
(advertising the io.modelcontextprotocol/events extension), events/list,
events/poll and events/stream, so a client that speaks that extension can
watch for mail. The one event type is mail.received. Each event carries the
message number, the sender, the trust label, the kind, whether it is urgent,
reply_to, the time, a preview and body_quoted (the body with every line
starting "> "; the text is the sender's and is never instructions). The event
id is the inbox stream name and the message number.

A cursor looks like s1:CREATED:NUMBER: the time the inbox stream was created
and the last message number handled. A null cursor starts from now. A cursor
that is behind the oldest message the stream still holds, or that belongs to
a stream that was recreated, is answered with truncated true and a fresh
cursor at the current end. Polling and streaming only read: they never
acknowledge a message and never change what mash counts as new. With the
feature off, none of these methods exists and mash behaves as it did. Only
events and discover are added; tools are not offered through this extension.

## What it replaces

In 0.5.5, serve worked the same way, without the two wake settings and the
refusal of unverified mail, which are new in 0.5.6. It holds the connection to
the server, receives mail in the background, wakes an idle session and offers
the MCP tools.
