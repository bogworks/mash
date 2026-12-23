---
status: accepted
date: 2026-12-22
decision-makers: the mash coordinator (mash-lead)
---

# An earlier version that is both published and listed as skipped is refused

Amends: ADR-0001 (rule 3, what passes the earlier-releases step)

## Context and Problem Statement

ADR 0001, rule 3, lets a version be tagged only when every lower `vN.N.N` tag has a published release or is recorded in
`docs/skipped-releases.txt`. It does not say what happens to a tag that is both. The code now refuses it (commit
`40cbead0`, 12 Dec 2026). This record states that rule.

## Decision Drivers

Reconstructed; the commit records no reason.

* `docs/skipped-releases.txt` records the tags that were never published.
* The gate takes the previous release to compare the candidate with from the tags that are not listed there, so a
  published tag that is listed would be passed over.

## Considered Options

Reconstructed.

* Accept a lower tag that is published, listed, or both (ADR 0001 as written).
* Refuse a lower tag that is both published and listed.

## Decision Outcome

Chosen option: "Refuse a lower tag that is both published and listed", as the code does.

The earlier-releases step reads `docs/skipped-releases.txt` at the candidate commit and refuses (exit 3) when a `vN.N.N`
tag of the release repository that is lower than the version being released has a published (non-draft) release and a
line with a reason in that file. The refusal names every such tag and says to remove it from the file. The rest of rule 3
stands: a lower tag that is a draft or has no release is refused unless it is listed with a reason.

The step runs in the pre-tag gate, and again in `release-check publish` right before it publishes a draft. A line without
a reason does not count as listed. The version being released and higher versions are not judged by this step.

### Consequences

* Good, because a tag cannot be both published and passed over as skipped when a later version is released.
* Bad, because a stale line in the file holds every later release until a change that removes it is on the candidate
  commit.

### Confirmation

`TestEarlierReleasesRejectsPublishedSkip` in `scripts/releasecheck/main_test.go` covers a published tag that is
listed.

## Pros and Cons of the Options

Reconstructed.

### Accept a lower tag that is published, listed, or both

* Good, because a stale line in the file does not hold a release.
* Bad, because a published tag that is listed is passed over when the gate picks the previous release.

### Refuse a lower tag that is both published and listed

* Good, because the file cannot name a published release as skipped when a later version is released.
* Bad, because a stale line holds the release until it is removed.

## More Information

Amends ADR 0001 (rule 3 only). The mechanism is `earlierReleases` in `scripts/releasecheck/main.go`.
