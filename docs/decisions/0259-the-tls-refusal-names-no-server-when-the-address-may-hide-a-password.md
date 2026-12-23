---
status: accepted
date: 2026-12-22
decision-makers: the mash coordinator (mash-lead)
---

# The TLS refusal names no server when a piece of the address may be a password

Amends: ADR-0146 (the refusal only)

## Context and Problem Statement

ADR 0146 says of the refusal of a plain connection: "It names the scheme and the host (never the URL's userinfo)". When
an address holds a user or password and has a `/`, `?`, `#` or `,` before its last `@`, it can be read in more than one
way (`natsauth.MalformedUserinfo`). The piece the refusal would name as a host may then be part of the password.

## Decision Drivers

* No part of a password is printed.
* A refusal says which server it is about where that is safe.

## Considered Options

* Name the scheme and host, as ADR 0146 says.
* Name no server for such an address.

## Decision Outcome

Chosen option: "Name no server for such an address", because naming one could print part of a password. This covers the
plain-connection refusal and the refusal of an unsupported scheme. Every other address keeps the scheme and the host.

### Consequences

* Good, because no part of a password is printed by the refusal.
* Bad, because for a valid list of several servers with users, which reads the same way, the person is not told which
  entry was refused.

### Confirmation

The `RequireTLS` tests in `internal/natsauth` cover lists with users.

## Pros and Cons of the Options

### Name the scheme and host

* Good, because the person sees which entry was refused.
* Bad, because the piece named as a host may be part of the password.

### Name no server for such an address

* Good, because no part of a password is printed.
* Bad, because the person is not told which entry was refused.

## More Information

Amends ADR 0146. The mechanism is `RequireTLS` in `internal/natsauth/natsauth.go`.
