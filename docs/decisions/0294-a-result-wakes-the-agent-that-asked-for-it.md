---
status: accepted
date: 2026-12-24
decision-makers: Randy Bias (mash maintainer)
---

# A result wakes the agent that asked for it

Amends: ADR-0027

## Context and Problem Statement

A `result` never woke an idle session ([ADR 0027](0027-mail-kinds-decide-wake-or-wait.md)). An agent that asked
others for work and went idle was therefore not woken when they answered, and could wait up to an hour for the backlog wake
([ADR 0151](0151-a-backlog-over-the-wake-count-or-age-wakes-the-session-whatever-the-kinds.md)) or until someone typed (#3060).

On 2026-12-24 Randy confirmed ("OK, confirmed.") that a result wakes an idle agent when it answers a task, question or blocker
that agent sent itself. A result to a result or an fyi still wakes nobody.

The reply link is signed ([ADR 0063](0063-in-reply-to-is-signed-and-a-sender-can-declare-a-relay-with-a-signed-mash-via-both-are-shown-only-when-they-verify.md)), but it is still only its sender's claim. The
recipient has to know by itself what it asked, also after a restart and when it asked with `mash send`.

## Decision Drivers

* An answer that was asked for reaches an agent that waits for it.
* Nobody can wake a session by claiming to answer it.
* No new setting, no change on the wire, no new permission.

## Considered Options

* The asker keeps a note of each message it asked something with (chosen).
* The asker reads the original back from the other endpoint's inbox.
* The answer states the kind of the message it answers.

## Decision Outcome

Chosen option: the asker keeps a note. When the server has acknowledged a send of kind `blocker`, `question` or `task`, mash writes an
empty file, `asked/<recipient>@<number>`, in the endpoint's state directory. The MCP tool, `mash send` and `mash-mail` all send
through the one function that writes it. The folder has mode 0700, the files 0600, and no message text is kept.

A held `result` wakes like a `task` when its sender is verified and a note exists for that sender and the number in its signed reply
link. mash looks for the note when it decides the wake, not only when the mail arrives, so an answer that overtakes the note still
wakes. Every result to the same message wakes, not only the first: the first may only say that work has started.

`mash serve` removes notes older than the inbox keeps mail, and no other file.

### Consequences

* Good, because an idle agent is woken by the answers it waits for, and by no other result.
* Good, because the notes outlive a restart.
* Bad, because a result does not wake when the asker has no note: it asked from another host or state directory, before the
  upgrade, or with a send that timed out and was not retried with its id, or the note could not be written. The result then waits, as
  every result did before.
* Bad, because the one who answers must set the reply link.
* Neutral, because a recipient that was deleted and made again numbers its mail from 1, so an old note can match and wake once
  more than needed.

### Confirmation

* `internal/endpoint/asked_test.go`: `TestAResultWakesTheOneWhoAsked`, `TestAnAnswerNobodyAskedForDoesNotWake`,
  `TestAnAnswerThatOvertakesTheNoteWakes`, `TestAnAnswerAfterARestartWakes`, `TestASendWithoutANoteStillSends`,
  `TestAskedNotesArePrivateAndCleanedByAge`, `TestOnlyAVerifiedResultAnswers`.
* `cmd/mash/asked_test.go`: `TestSendsFromTheCLIAndTheToolNoteWhatTheyAsked`.

## Pros and Cons of the Options

### The asker keeps a note

* Good, because it relies on nothing the other side says.
* Bad, because it is known only where the note was written.

### Read the original back from the other inbox

* Good, because it works from any host.
* Bad, because an endpoint may not read another's inbox
  ([ADR 0007](0007-one-nats-user-per-endpoint-least-privilege.md)).

### The answer states the kind

* Good, because nothing is stored.
* Bad, because it is again the sender's claim, and it adds a header.

## More Information

* Issue #3060; #3061 changed the wording first.
