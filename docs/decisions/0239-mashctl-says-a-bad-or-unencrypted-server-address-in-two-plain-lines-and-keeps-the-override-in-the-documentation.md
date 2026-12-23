---
status: accepted
date: 2026-12-09
decision-makers: mash maintainer, UX review H2 of 2026-12-09 (PR #2483)
---

# mashctl says a bad or unencrypted server address in two plain lines and keeps the override in the documentation

## Context and Problem Statement

ADR 0146 and ADR 0187 say that the refusal of a plain URL names the scheme and the host, the override, and the fix (a
`tls://` URL and, for a private certificate authority, the CA setting). `mashctl` printed that as four lines. A person
who had typed a malformed address (`notaurl`) was told about encryption and offered the switch that turns it off before
anything else. What does `mashctl` say, and where do the override and the private-CA pointer live?

## Decision Drivers

* A newcomer who mistyped an address needs to know what is wrong with the address, not the danger switch.
* The override must stay documented and findable.
* `mash` and `mash-mail` have words that tests and documents already quote.

## Considered Options

* Keep the long refusal in every program, as ADR 0146 and ADR 0187 say.
* `mashctl` says two plain lines; the override and the private-CA pointer are in the documentation (chosen).
* Say two lines in every program.

## Decision Outcome

Chosen option: the second. In `mashctl`, every verb that uses the server, in text and with `--json`, says
`error: <address> is not a server address` with `hint: use tls://host:4222` for an address with no scheme (while the
override is unset), no host, or a port that is not a number from 1 to 65535, and `error: <address> is not encrypted`
with `hint: use tls://<host:port>` for a `nats://` address (`wss://<host:port>` for `ws://`). The password of the address
is masked, the address named is the bad one when several are listed, a verb that changes something adds
`; nothing was changed`, and `doctor` says the same sentence on its `server` row. Neither line names
`MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION`, `MASH_CA` or `tls_ca`; they are explained in `docs/tls-and-clusters.md` and
`docs/nats-server.md`. `mash` and `mash-mail` keep their own refusal and accept a `tls://` or `wss://` address as it is
given. This departs from the refusal clause of ADR 0146 and ADR 0187 for `mashctl` only; they are otherwise unchanged.

### Consequences

* Good, because a mistyped address is said as a mistyped address.
* Good, because the hint is a command-shaped fix that works as written.
* Bad, because the error alone no longer names the override; a person who wants plain text reads the documentation.
* Neutral, because the exit code and the rule (TLS to any host, one override) are unchanged.

### Confirmation

`TestServerAddressSaysWhatIsWrong`, `TestServerAddressDoctorRow` and `TestServerAddressInit` in `cmd/mashctl`, the
`natsauth` tests of `RequireTLS`, and the `mash` tests that keep the old words.

## Pros and Cons of the Options

### Keep the long refusal

* Good, because one sentence serves every program.
* Bad, because it leads a newcomer to the override.

### Two lines in `mashctl`, the override in the documentation

* Good, because the first thing said is the thing that is wrong.
* Bad, because two programs have two sentences.

### Two lines in every program

* Bad, because tests and documents of `mash` quote its words.

## More Information

ADR 0146, ADR 0187; spec rule "A server address that cannot be used is said the same way everywhere" in
`spec/next.json`.
