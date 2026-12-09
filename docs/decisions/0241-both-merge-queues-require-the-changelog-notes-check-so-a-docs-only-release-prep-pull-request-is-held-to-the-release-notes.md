---
status: accepted
date: 2026-12-09
decision-makers: mash lead, on the codex review of #2473
---

# Both merge queues require the changelog-notes check, so a docs-only release-prep pull request is held to the release notes

Amends: ADR-0157

## Context and Problem Statement

v0.6.3 failed to draft at the tag, on a rubric 7 line of the change log that no pull request check had run. The release-prep pull request
that adds a section to `CHANGELOG.md` and `docs/release-notes/` is docs-only, so it takes the docs queue, which ADR 0157 limits to the docs
lint and `adr-lint`. The draft job of `release.yml` is the only place the release-notes commands ran, and it runs at the tag push, when a
bad entry costs a release.

## Decision Drivers

* A bad change log entry should fail the pull request that adds it, not the tag.
* A release-prep pull request is docs-only and must still be held to the notes.
* A required check must never stall a pull request that does not touch the notes.

## Considered Options

* Leave the notes to the draft job at the tag (today).
* Run the notes check in the default queue only; a docs-only release-prep pull request would not meet it.
* A `changelog-notes` job in `lint.yml`, required as a queue condition and a merge condition of both queues (chosen).

## Decision Outcome

Chosen option: the third.

* **The job** `changelog-notes` (`lint.yml`) runs `scripts/ci-changelog-notes`: the draft job's notes commands of `release.yml`
  (`release-page`, `check-entry`, `check-notes`) on every released section of `CHANGELOG.md` from 0.5.7.
* **When it runs.** On a pull request whose diff touches `CHANGELOG.md`, `docs/release-notes/`, `scripts/changelog/`,
  `internal/releasenotes/`, `scripts/ci-changelog-notes`, `.github/workflows/lint.yml` or `.github/workflows/release.yml`. Otherwise it
  passes at once. It has no `needs` and no draft skip, so it always reports success or failure.
* **The queues.** Both queues require `check-success = @github-actions/changelog-notes` as a queue condition and as a merge condition. Only
  success counts: the job never skips, so a skipped or neutral conclusion (a cancelled run) is not accepted.
* **ADR 0157 is amended** in one respect: the docs queue is no longer "the docs lint alone". It also needs this check.

### Consequences

* Good, because a bad release note fails the release-prep pull request, and a batch that combines notes changes is checked whole.
* Good, because the check passes at once on any pull request that touches none of its paths, so a docs-only pull request waits no longer.
* Bad, because a docs-only pull request now needs docs lint plus this check, and a pull request that touches the change log waits for the
  script, which builds `scripts/changelog` and reads every released section.

### Confirmation

`internal/release/mergify_test.go` pins the plain condition in both queues' `queue_conditions` and `merge_conditions`, and that the job is
named `changelog-notes`.

## Pros and Cons of the Options

### Notes at the tag only

* Bad, because it failed v0.6.3 at the tag, on a line a pull request check could have caught.

### Default queue only

* Bad, because a release-prep pull request is docs-only and takes the docs queue.

### Required in both queues

* Good, because it covers the pull request that carries the notes.
* Bad, because the docs queue is no longer docs lint alone.

## More Information

Amends ADR 0157. PR #2473. `docs/branch-protection.md` lists the check.
