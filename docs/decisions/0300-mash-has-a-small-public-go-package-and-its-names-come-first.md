---
status: accepted
date: 2026-12-26
decision-makers: the mash maintainers
---

# mash has a small public Go package, and its names come first

## Context and Problem Statement

A Go program that wants a mailbox has to start the `mash` command and read its output. It polls, and it cannot receive a
live prompt. The code that could do better is under `internal/`, where no other module can use it. It was written for one
session of Claude Code: it prints, reads that session's environment, and shares settings across the process. Which part of
it do we open, and under which names?

## Decision Drivers

* A program receives without polling, and confirms a mail only after it has saved its work.
* It knows who sent each mail and prompt, and cannot turn that check off.
* It can stop at any moment and go on later without losing a mail.
* Several endpoints fit in one process.
* The commands, their output, the stored data and what goes over the wire stay as they are.
* A name that others use is hard to take back, so there are few.

## Considered Options

* A. A new, small package at the root of this module, over the code that the commands use.
* B. Make `internal/endpoint` public as it is.
* C. A module of its own, in its own repository.
* D. No package; more JSON from the commands.

## Decision Outcome

Chosen option: A. `github.com/bogworks/mash`, package `mash`, has the version of mash and is marked experimental: a name may
change from 0.7 to 0.8, never from 0.7.0 to 0.7.1.

Its names are settled here, in one file, before there is code behind them. For now the package is in `internal/mash`,
where no other module can use it. It moves to the root of the module when `mash`, `mashctl` and `mash-mail` run on it, and
no release has it at the root before that.

The names follow these rules:

* **Connecting and holding the name are two calls.** `Open` is enough to send, ask and look up. `Hold` makes the program the
  one that gets the mail, and shows it online.
* **Confirming is a call of its own.** `Receive` and `Fetch` never confirm. A mail that is not confirmed comes
  again, as long as the mailbox has it.
* **A mail carries its proof**: the sender, how well that is proven, and what was signed, to keep.
* **A mail has a key that stays the same when it is sent again**, so that a receiver can tell a second copy at any time.
* **No type of another module is in a public name**, neither of the SAP Go SDK nor of the NATS client. Either can then
  change without breaking a program that uses mash.
* **Nothing is shared by the whole process.** Settings are in `Options`, and only `OptionsFromEnv` reads the environment.
  The package prints nothing.
* **Errors that ask for a different next step are different errors.** The others are text. That mail was lost, because the
  mailbox was full, is to become an error of its own that does not end `Receive`; it gets its name when something returns it.
* **Mail whose sender is not proven is never returned**, and there is no option for it. It goes to the program's log, with
  the claimed sender and the reason.
* **A program registers under the agent name `mash`**, in the field where a session of Claude Code has `claude-code`. No
  field is added, and mash of earlier versions reads it as it is.

Creating and removing endpoints, setup, keys, policy and everything about Claude Code stay out.

### Consequences

* Good, because a program can receive mail and prompts as they come.
* Good, because the commands and other programs run the same code, tested once.
* Bad, because every public name has to be kept for the length of a minor version.
* Bad, because a program that uses it takes on the NATS client and mash's Go version.
* The directory record of an endpoint still says `claude-code`, also when a program runs under it: `mashctl` writes the
  record before anybody knows what will run there. mash decides nothing by that field.

### Confirmation

* A test fails when a public name changes without a release note, and when a public name shows a type of another module.
* A test runs two endpoints in one process.
* An example program receives, saves and confirms mail and answers a prompt, and the tests run it.

## Pros and Cons of the Options

### A. A new, small package at the root of this module

* Good, because what is public is chosen name by name.
* Bad, because there is one more layer between the commands and the code.

### B. Make `internal/endpoint` public as it is

* Good, because it is the least work.
* Bad, because more than 100 names would be public, most of them about one session of Claude Code, and some with types of
  the SDK and the NATS client.

### C. A module of its own

* Good, because it could have its own version.
* Bad, because each change to both needs two releases, and the two could disagree about what goes over the wire.

### D. No package; more JSON from the commands

* Good, because it serves every language.
* Bad, because a program still has to poll or keep a second process running, and the mail is confirmed by that process, not
  after the work is saved.

## More Information

The names are in [`internal/mash/mash.go`](../../internal/mash/mash.go). ADR 0063 has the signed number of the mail that a mail answers,
and the signed statement that a mail passes on another.
