---
status: accepted
date: 2026-12-02
decision-makers: Randy Bias (mash maintainer; ruling of 2 Dec 2026, relayed by the planner and the mash lead)
---

# Experimental features are switched on by a flag, a variable or a config key

## Context and Problem Statement

mash is about to carry work that is not ready for everyone: the first is mail as an MCP Events event
(its ADR follows in the next pull request), and the security
policy work will follow. Each needs a switch that is off by default, changes nothing for a user who does not touch
it, and can be seen from outside. Without one shared shape, each feature would invent its own flag name, variable
and key, and `mash status` would have no single place to say what is on.

## Decision Drivers

* Off by default; with it off, behaviour, output and files are what they were.
* One shape for every later feature, so a person learns it once.
* A feature that is on must be visible, with where it was set.
* Never refuse to start because of a feature name: a name from a newer mash must not stop an older one.

## Considered Options

* One boolean flag, variable and config key per feature.
* One repeatable `--feature NAME`, one `MASH_FEATURES` comma list and one `features` config key.
* A build tag or a second binary for experiments.

## Decision Outcome

Chosen: one repeatable flag, one variable, one config key, each naming features.

* `mash serve --feature NAME` (repeatable, or `--feature=NAME`).
* `MASH_FEATURES`: a comma-separated list of names.
* config.json `"features"`: an array of names.
* Precedence, highest wins: the flag, then the variable, then the config key. The highest source that sets any name
  supplies the whole list; lists are not merged, so a person can see from one place what is on. A source that is set
  but empty counts as not set.
* `mash status` and `mash version` (text, `--json` and the MCP tools) list the features that are on and where each
  was set (`flag:--feature`, `MASH_FEATURES` or `config.json`). Nothing extra is printed when none is on; `--json`
  carries a `features` array that is empty then.
* An unknown name is dropped and warned about on standard error (`warning: unknown feature "x"; known: events`), and
  everything else carries on. It is never an error.
* Help marks the flag experimental: it may change or go away without the notice a stable option gets.
* Only `mash serve` takes the flag, because it is the process that runs a feature. `mash status` and `mash version`
  read the variable and the config key, so they show what a serve started without the flag would not.

The known names today: `events`.

### Consequences

* Good, because a feature added later is one name in one list, with no new flag, variable or key.
* Good, because what is on is visible in `status` and `version`, so a bug report says it.
* Neutral, because a serve started with the flag is not seen by `mash status` run at a shell: that command shows the
  variable and the key only.
* Bad, because "highest source wins as a whole list" can surprise a person who sets the variable and expected the
  config key's features to stay on.

### Confirmation

Unit tests of the resolver (precedence, no merging, an empty higher source, unknown names, duplicates), the flag
parsing of `mash serve`, and the text and JSON of `mash status` and `mash version`, including that a broken config
never makes `mash version` fail.

## Pros and Cons of the Options

### One flag, variable and key per feature

* Good, because each is self-describing.
* Bad, because every feature adds three names to document and test, and `status` has to know each one.

### One list-valued flag, variable and key

* Good, because adding a feature adds a name, not a mechanism.
* Bad, because a typo is a name nobody knows, which is why unknown names warn.

### A build tag or a second binary

* Bad, because users could not turn it on without a different download, and it would not be visible at runtime.

## More Information

* Randy's ruling, relayed by the planner (mail #896, 2 Dec 2026), asks for this pattern for later flags.
* Related: [ADR 0023](0023-own-minimal-mcp-server-with-pinned-revisions.md) (the first feature, Events, departs from
  its handshake only while the feature is on).
