---
status: accepted
date: 2026-12-10
decision-makers: Randy Bias (mash maintainer)
---

# The directory tells a recreated stream by an epoch and a per-key generation

Amends: ADR-0210

## Context and Problem Statement

[ADR 0210](0210-a-directory-write-reads-only-the-newest-record.md) stops an older directory read from replacing a newer one by
comparing KV revisions, which are sequences of the directory stream. A stream restored from a backup, or deleted and
made again, numbers its records from a lower sequence, so a revision no longer says which read is newer. A full load
copes, but three paths do not (issue 2066): a sender read at a lower revision than the cached one is refused after a
recreate, so mail signed by the sender's new key is labelled unknown-signer until the next full load; a load of the old
stream that installs after a load of the recreated one resets the revisions and installs the old records again; and a
concurrent install at a reused revision is overwritten by a re-read. How does the directory tell a newer read from an
older one when revisions can go back?

## Decision Drivers

* A restore or a recreate happens rarely and must not leave a wrong record in use until the next load.
* The fix does not add revision rules: revisions stay a hint, and the new counters never go back.

## Considered Options

* Leave the three paths to the next full load (today)
* Count recreates (an epoch) and installs (a generation per key), and decide with those

## Decision Outcome

Chosen option: "an epoch and a per-key generation". `dirEpoch` counts the times the stream was found recreated (its
creation time changed, or was set for the first time). A full load notes the epoch it starts from, and installs nothing if the epoch moved before the
install, so a load of the old stream cannot undo one of the new stream. `dirGen` gives each key the next value of one
rising counter at every install of that key, and a re-read replaces a record only while the key still has the generation
the load saw, so a reused revision cannot hide a concurrent install. A load that finds the stream recreated, with a key
it read again installed since, cannot tell which stream that install is from: it installs nothing and changes nothing,
and the next poll decides. A sender read that is below the cached revision asks
for the stream's creation time once: a time different from the one the cache was read under means a recreate, and the
read is installed after the revisions are emptied and the epoch is moved; the same time keeps today's refusal.
A sender read dropped because a recreate was found while it was in flight is made once more, and is not remembered as a
failed lookup. A record read by key on an open client is dropped and read once more in the same way.

### Consequences

* Good, because the three paths no longer need a later full load to correct them.
* Good, because the counters never go back, whatever the stream numbers.
* Bad, because a load that started before a recreate is dropped and runs again at the next poll.
* Bad, because a sender read that is below the cached revision costs one state read.

### Confirmation

`directory_generation_test.go` has a test for each of the three paths; the existing directory tests pass unchanged.

## Pros and Cons of the Options

### Leave the three paths to the next full load (today)

* Good, because nothing changes.
* Bad, because mail can be labelled unknown-signer, or an old record used, until the next full load.

### Count recreates (an epoch) and installs (a generation per key), and decide with those

* Good, because the decision no longer depends on revisions that can go back.
* Bad, because it adds two counters to keep correct.

## More Information

Amends [ADR 0210](0210-a-directory-write-reads-only-the-newest-record.md); builds on [ADR 0253](0253-a-key-learned-outside-the-directory-poll-is-no-replacement.md).
