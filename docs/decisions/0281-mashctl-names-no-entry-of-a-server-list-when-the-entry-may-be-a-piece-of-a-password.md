---
status: accepted
date: 2026-12-23
decision-makers: the mash coordinator (mash-lead)
---

# mashctl names no entry of a server list when the entry may be a piece of a password

Amends: ADR-0239 (naming the bad address of a list only)

## Context and Problem Statement

ADR 0239 says that with several servers listed, `mashctl` names the address that is wrong. A password that holds a comma,
`/`, `?` or `#` can make the list read in more than one way (`natsauth.MalformedUserinfo`), and the entry that looks bad
may then be part of the password.

## Decision Drivers

* No part of a password is printed.
* The error says which address is wrong where that is safe.

## Considered Options

* Name the bad entry, as ADR 0239 says.
* Name no entry when it may be a piece of a password.

## Decision Outcome

Chosen option: "Name no entry when it may be a piece of a password", for the reason ADR 0259 gives: naming one could
print part of a password. The error is `an address in the server list is not a server address` with the hint
`take the user and password out, or percent-encode the password; each address is tls://host:4222`.

The test errs on the safe side and looks at the whole list: `mashctl` may name no entry when any entry holds a user, even
if the list is meant as written. `tls://u:p@a,tls://v:q@b,tls://c:99999` names none.

### Consequences

* Good, because no part of a password is printed by this error.
* Bad, because the person may not be told which entry is wrong.

### Confirmation

`TestStatusAndDoctorWithCommaInPassword` in `cmd/mashctl`, and the `RequireTLS` tests in `internal/natsauth`.

## Pros and Cons of the Options

### Name the bad entry

* Good, because the person sees which entry to correct.
* Bad, because the piece named may be part of the password.

### Name no entry when it may be a piece of a password

* Good, because no part of a password is printed.
* Bad, because the person must find the wrong entry.

## More Information

Amends ADR 0239. ADR 0259 is the same choice for the TLS refusal.
