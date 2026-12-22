---
status: accepted
date: 2026-12-10
decision-makers: Randy Bias (mash maintainer)
---

# Every mashctl usage error names what is wrong and hints at the help of the verb the person was in

## Context and Problem Statement

A person who types a command line mashctl does not accept met five shapes of answer. An unknown flag printed
`error: unknown flag --bogus` with no hint, because the specification's rule for a wrong command line says so
("An option that does not exist: 'error: unknown flag --x', with no hint") and [ADR 0168](0168-a-hint-is-a-command-that-fixes-the-problem-or-there-is-no-hint.md)
makes a hint a command that fixes the problem. A global flag with no value printed `mashctl: --server needs a value`,
under another prefix. `mashctl version extra` printed `error: unknown argument`, which does not name the argument.
`mashctl limits` with nothing after it printed a bare usage block on standard error. `mashctl endpoint help` said
`unknown command "help"` while `mashctl help` worked. A person who gave the endpoint address as a flag
(`mashctl endpoint show --endpoint acme.demo.bob`) was told the address was missing, or that the flag was unknown, and
not that the address is an argument. A bad key on `endpoint set` took three lines and said "argument 2".

## Decision Drivers

* One shape for every usage error, so a person learns it once: `error: <what>`, then `hint: <command>`.
* An error names what the person typed, so they can find it in a long command line, and never a secret.
* A hint is a command a person can run. `mashctl <verb> --help` is one, and ADR 0168 accepts `--help` as an error's
  hint.
* The hint for a flag given in place of the address is the command written right.

## Considered Options

* Every usage error of mashctl is `error: <what>` and a hint of the help of the verb the person was in; the address
  given as a flag gets the command written with the address in its place (chosen).
* Keep the unknown flag without a hint, and fix only the prefix and the names.

## Decision Outcome

Chosen option: the first. Exit 2 and nothing attempted, as before; the text and the `--json` object carry the same
two things.

* An unknown flag, wherever it stands, with or without a value: `error: unknown flag --bogus`, `hint: mashctl <verb>
  --help` for the verb the person was in (`mashctl --help` when there is none). The name is shown through
  `config.Clean`, cut at 40 characters, and never a value after `=`.
* A flag without its value: `error: --server needs a value`, the same hint. The `mashctl:` prefix is gone.
* A word that is not a verb: `error: unknown command "frob"`, `hint: mashctl --help`; inside a group,
  `hint: mashctl endpoint --help` or `hint: mashctl limits --help`. `mashctl limits frob` says the same instead of
  `mashctl limits takes show or apply`.
* An argument a command does not take: `error: unknown argument "extra"`, quoted as `unknown command` is (before:
  `unknown argument`, or for a verb with no argument at all, `too many arguments`). A word longer than 40 characters,
  or shaped like a seed, a JWT or a URL with a user, is not repeated: `error: unknown argument`. `-` is an unknown
  argument for every command (`mashctl -`, `status -`, `limits -`, `endpoint -`).
* `--` is not supported: `error: -- is not supported`, the same hint, rather than a second way to write an argument.
* A flag that takes no value, given one (`--detail=x`, `--no-color=1`, `--json=true`, `doctor --strict=yes`,
  `delete --yes=no`): `error: --detail takes no value`; `--json=true` is answered in JSON. `-h` and `--help` are help
  wherever they stand for `status`, `doctor` and `version`, which take no value.
* A flag that lost its value, with `--json` anywhere in the arguments: the error is the JSON object (`--json` is not
  taken as the value). A negative number is a value, so `--limit -1` says what the flag needs, not that a value is
  missing.
* The verbs `endpoint` replaced (`add`, `reissue`, `retire`) are the same error: `error: add was removed`, `hint:
  mashctl endpoint create <address>`, exit 2, and the object with `--json`. Before: `mashctl: add was removed. Use:
  ...`, with no hint and nothing on standard output under `--json`.
* A verb group, or mashctl itself, run with nothing after it: `error: limits needs a verb`, `hint: mashctl limits
  --help` (`error: mashctl needs a verb`, `hint: mashctl --help`). Neither the specification nor an earlier decision
  asks for help in this case, and an error is the shape of every other wrong command line. The usage block is no
  longer printed.
* `help` is accepted in every group, as `--help` is: `mashctl endpoint help`, `mashctl limits help`.
* The endpoint address given as a flag (`--address`, `--addr`, `--name`; the global `--endpoint` is the owner selector, and without an address
  it keeps `error: missing the endpoint address (owner.group.name)`) to a command that takes
  it as an argument: `error: the address is an argument, not a flag`, `hint: mashctl endpoint show acme.demo.bob`,
  with the address the person gave, and only when it is an endpoint address; with none, or one that is not (and `--name --dry-run` is none: a word that starts with `-` is never the address), the hint is `mashctl endpoint show --help`, never an example address. The hint is the person's own command and never
  more: the flags they typed are kept by name (`--dry-run` always), a flag that takes a value shows `VALUE`, the keys
  of `set` and `unset` are kept (`host=VALUE`; `KEY=VALUE` for a word that is not a key), no value is repeated, and
  `--json` is left out. A malformed address keeps its text only in the positional form.
* A key `set` or `unset` does not take: `error: bogus is not a key you can set`, `hint: mashctl endpoint set --help`,
  which lists the keys. A label key whose name is not valid adds what a label name is.
  The key is shown only when it is shaped like a key name (letters, digits, `.`, `_`, `-`, at most 40 characters);
  anything else is `error: not a key you can set`, since it may be a value typed in the wrong place. A value-shaped
  word that passes (`hunter2`) is shown: keys are not secrets.
* A `--json` written between a group and its verb (`mashctl limits --json show`) is a global option like any other,
  and is no longer reported as an unknown flag.

This departs from the specification's rule that an unknown flag has no hint, and from the 0.6.1 planned wording of the
same rule in `spec/next.json` (rules_next), which is changed for mashctl. `mash` keeps its own unknown-flag line,
without a hint; this decision does not change it. The experimental `mashctl policy` commands follow the same shape:
an unknown command, a missing verb, an unknown flag, a stray argument and a missing or invalid value end with `mashctl policy <verb> --help` (`mashctl policy --help` for the group).

### Consequences

* Good, because every usage error reads the same and ends with a command to run.
* Good, because an error names the flag, the argument or the key that is wrong.
* Bad, because mashctl and mash now differ on an unknown flag: mashctl hints and mash does not.
* Neutral, because a script that read the usage block from `mashctl limits` on standard error reads one error line.

### Confirmation

The `x-output-next` cases of the commands in `spec/mashctl.json` and the amended rule in `spec/next.json` show the
output. `cmd/mashctl/usage_errors_test.go` runs every verb with an unknown flag before and after it, with and without a
value, a flag without its value, an unknown argument and a bare group, in text and `--json`, and checks that no line
passes 80 columns.

## Pros and Cons of the Options

### Every usage error has the help of the verb as its hint

* Good, because one shape, and a hint that always runs.
* Bad, because for an unknown flag the hint repeats what `--help` lists, not a fix.

### Keep the unknown flag without a hint

* Good, because it matches the specification as written and `mash`.
* Bad, because it is the one usage error with no next step.

## More Information

Departs from the specification rule "A wrong command line gets one error line in a fixed form, and one hint" for an
option that does not exist. Builds on [ADR 0168](0168-a-hint-is-a-command-that-fixes-the-problem-or-there-is-no-hint.md),
which accepts `--help` as an error's hint.
