---
status: accepted
date: 2026-12-24
decision-makers: the mash maintainers
---

# A published release's page may differ from the notes at its commit

## Context and Problem Statement

[ADR 0156](0156-a-release-has-a-one-screen-change-log-entry-and-release-notes-the-release-page-is-built-from-the-notes.md) has
`--assets` require the page body to equal the notes file, and
[ADR 0105](0105-a-releases-notes-are-its-change-log-section-and-open-with-a-summary-and-an-upgrading-section-and-the-release-gate-refuses-one-that-does-not.md)
equality with the change-log section below 0.5.7. `docs/release.md` allows a published page to be corrected, for example to
add a known issue. The tag does not move, so every later `--assets` run on a corrected release failed
([#2632](https://github.com/bogworks/mash/issues/2632)).

## Decision Drivers

* A correction `docs/release.md` allows must not make a published release fail verification.
* A draft still publishes only the reviewed text.
* No new flag, record or other mechanism.

## Considered Options

* A. Compare the page with the notes for a draft only.
* B. Accept a corrected page only where something records the correction.

## Decision Outcome

Chosen option: A, because B needs a new record that the gate reads.

`release-check --assets` compares the page with the notes at X only while the release is a draft. Once it is published, the
text may differ. The other body checks (Summary and Upgrading, the compare link, no commit hash lines, no placeholder) and
every other check still run.

### Consequences

* Good, because a corrected release can be verified again.
* Bad, because the gate does not notice any other change to a published page's text, including one made between the
  `--assets` run on the draft and publication and found only by a later run.

### Confirmation

`TestCheckAssets_publishedPageText` in `scripts/releasecheck`: a published release with a corrected page passes, a draft
with differing text is refused, and a published release with a bad page or another asset is refused.
`TestReleaseBodyReads_notesFile` states the case for the notes file.

## Pros and Cons of the Options

### A. Compare the page with the notes for a draft only

* Good, because it needs nothing new.
* Bad, because a later change to the text goes unnoticed.

### B. Accept a corrected page only where something records the correction

* Good, because an unrecorded edit would still be refused.
* Bad, because it is a new record to define, write and check.

## More Information

Amends [ADR 0156](0156-a-release-has-a-one-screen-change-log-entry-and-release-notes-the-release-page-is-built-from-the-notes.md)
and [ADR 0105](0105-a-releases-notes-are-its-change-log-section-and-open-with-a-summary-and-an-upgrading-section-and-the-release-gate-refuses-one-that-does-not.md);
their files are unchanged.
