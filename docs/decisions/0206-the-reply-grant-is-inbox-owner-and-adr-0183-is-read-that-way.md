---
status: accepted
date: 2026-11-30
decision-makers: mash lead (correction of record; no new decision)
---

# The reply grant is `_INBOX.<owner>.>`, and ADR 0183 is read that way

Amends: ADR-0183

## Context and Problem Statement

[ADR 0183](0183-the-reply-grant-on-inbox-and-srv-stays-and-is-stated-as-outside-the-mail-policy.md) keeps the endpoint's
reply grant and says it is outside the mail policy. It writes the grant as `_INBOX.>`. The code grants
`_INBOX.<owner>.>`: replies go to the inboxes of the endpoint's own owner only (`internal/admin/permissions.go:67`),
following [ADR 0145](0145-an-endpoint-address-is-owner-group-instance-and-0-5-5-is-a-hard-cut-with-no-migration-in-mash.md)
and [ADR 0155](0155-a-listset-endpoint-may-publish-replies-only-under-its-own-owner-inbox-prefix.md). A reader of ADR 0183
gets the wrong grant (issue #1796). An accepted ADR is not rewritten, so the correction is a record of its own.

## Decision Drivers

* A reader of an ADR must get the grant the code issues.
* An accepted ADR is never rewritten.

## Considered Options

* Rewrite ADR 0183 in place. The ADR lint refuses it, by design.
* Write a new record that amends it.

## Decision Outcome

Chosen option: a new record. Wherever ADR 0183 says `_INBOX.>`, read `_INBOX.<owner>.>`. ADR 0183's decision is
unchanged: the reply grant stays, and it is stated as outside the mail policy (`_INBOX.<owner>.>` and `$SRV.>`). Nothing
in the code changes.

### Confirmation

The grant is `_INBOX.<owner>.>` at `internal/admin/permissions.go:67`, and the listset compiler binds replies the same
way (ADR 0155).

### Consequences

* Good, because the two records and the code say the same thing about replies.
* Neutral, because ADR 0183 keeps its old wording; this record is where the correction lives.

## Pros and Cons of the Options

### Rewrite ADR 0183 in place

* Bad, because accepted records are immutable and the lint refuses the change.

### Write a new record that amends it

* Good, because history stays intact and the correction is findable from ADR 0183's number.
* Bad, because a reader of ADR 0183 alone does not see it until the index names the amendment.

## More Information

* Issue #1796. ADR 0145 is still `proposed` in the index although the code follows it; that is a separate item.
