---
status: accepted
date: 2026-12-23
decision-makers: mash-lead
---

# A delete removes the signing key the record in force names

## Context and Problem Statement

Under a policy every endpoint has a scoped signing key, kept in the key store and named by the account record. When the
key file is lost or replaced, every apply fails, and deleting the endpoint did not help: with no file the delete failed,
and with another file it left the old key trusted in the account ([issue 2706](https://github.com/bogworks/mash/issues/2706)).

## Decision Drivers

* A lost or changed key file has a repair.
* No signing key that is another tool's by its permissions is removed.

## Considered Options

* Keep restoring the file as the only repair, with a message that says so.
* Let a delete remove the key the record in force names, and also say how to restore the file.

## Decision Outcome

Chosen: "let a delete remove the key the record in force names", because a lost file would otherwise block every apply
for good.

When the key store has no key for the endpoint, or one the record in force does not name, the delete removes the keys
that record holds under the endpoint's address with the permissions mash gave it. A key of the same name with other
permissions is another tool's and stays (ADR 0204), unless mash's own key store holds it: what is in the store under
the endpoint's name is taken to be mash's. When the key store's key is the one named, only that key is removed,
as before.

### Consequences

* Good, because a lost or changed key file has a repair: restore it, or delete the endpoint.
* Bad, because the address of a deleted endpoint cannot be used again.
* Bad, because another tool's key with the same address and the same permissions is removed too when mash's file is
  missing: nothing tells the two apart.

### Confirmation

Unit tests in `internal/policy/engine` (build tag `policy`) delete an endpoint whose key file is missing and one whose
key file holds another key, and apply afterwards.

## Pros and Cons of the Options

### Keep restoring the file as the only repair

* Good, because a delete removes only a key mash can show it holds.
* Bad, because a lost file blocks every apply for good.

### Let a delete remove the key the record in force names

* Good, because delete then apply works again.
* Bad, because the address cannot be used again.

## More Information

[Issue 2706](https://github.com/bogworks/mash/issues/2706). Amends ADR 0265: restoring the key file is no longer the
only repair of a lost key file.
