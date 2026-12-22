---
status: proposed
date: 2026-12-22
decision-makers: Randy Bias (mash maintainer), not yet decided
---

# A registration may carry the address's group in its owner field

Amends: ADR-0188

## Context and Problem Statement

An endpoint served by the SAP Go SDK's host is up and answers prompts, but `mash who` lists it as offline and
`mash prompt` refuses to send to it ([#2628](https://github.com/bogworks/mash/issues/2628), seen on v0.6.1). What
should mash accept in the owner field of a registration?

A registration is what an agent answers when a tool asks who is there (`$SRV.INFO.agents`). It has a prompt subject,
such as `agents.prompt.acme.ops.bob`, and metadata, with an `owner` field among others. The two sides fill that field
from different places:

| | third position (`acme`) | fourth position (`ops`) | `owner` field says |
| --- | --- | --- | --- |
| mash | owner | group | `acme` |
| the SDK's host | agent | owner | `ops` |

The host follows SAP, which says the field matches the fourth position. mash departs from SAP by putting its group
there ([docs/sap.md](../sap.md)). The host lets a program set no other value.

mash checks a registration in one function, `Verify` in `internal/sapsdk/discovery/discovery.go`. Its last check
refuses a registration whose `owner` is not the directory record's owner
([ADR 0188](0188-under-s5-presence-also-checks-the-registration-account-and-owner-against-the-directory.md)). That
check was switched on in 0.6.0. The older code, still in the tree, does not compare the field, so 0.6.0 took back what
[#1039](https://github.com/bogworks/mash/issues/1039) had fixed. ADR 0188 names this cost.

[docs/sap.md](../sap.md) still promises the opposite: create `alice/sdk/reviewer`, run the SDK agent with owner `sdk`,
and mash finds it. Those steps end in the refusal.

## Decision Drivers

* An endpoint that is up should not be shown as offline.
* Nobody without an endpoint's private key may make mash accept a registration of their own making for it.
* No change to the SAP Go SDK or to the SAP protocol. Raising the field with Synadia is the maintainer's to do.
* mash's documentation and its behavior should agree.

## Considered Options

* (a) Leave the check as it is and wait for Synadia.
* (b) Also accept the address's group in the owner field, with every other check unchanged (proposed).
* (c) Stop comparing the field, and rely on the signed subject.

## Decision Outcome

Proposed: option (b). `Verify` accepts a registration when the `owner` field is the record's owner or the group in the
prompt subject. Any other value is still refused. These checks all stay:

* the signature (`id_sig`) verifies over the user key, account, agent, owner field and prompt subject;
* the subject is a prompt subject, and the directory has a record for its full address;
* the user key is the one that record holds now;
* the record has an account, and it is the registration's.

The address mash shows and prompts comes from the subject, never from the owner field.

### Why the comparison adds little

The signature covers the full prompt subject, and it must be made with the key the directory holds for that address.
So the signer is the endpoint itself, whatever the owner field says. That key holder can already write the expected
owner and pass. Comparing the field catches a host that fills it in differently; it does not stop an attacker.

### What each option changes

| | (a) wait | (b) owner or group | (c) not compared |
| --- | --- | --- | --- |
| `mash who`, SDK-hosted endpoint that is up | `offline`, and `warning: 1 discovery answer could not be verified` | `online`, no warning | `online`, no warning |
| `mash prompt` to it | `mash: acme.ops.bob is not online (no SAP registration answered)` | the prompt is sent | the prompt is sent |
| `mash who` and `mash prompt`, `owner` field names something else | refused, as above | refused, as above | accepted; the odd value is not shown |
| Endpoints served by mash | no change | no change | no change |
| New for someone who holds the endpoint's key | nothing | nothing they could not do by writing the owner | may also sign any owner value and be accepted |
| New for someone who does not | nothing | can replay an SDK-hosted endpoint's answer (below) | the same as (b) |

**Replay.** A registration's signature carries no time. Any endpoint under the same owner can ask for a registration,
keep the answer, and send it again after the real endpoint has stopped. `mash who` then shows the stopped endpoint as
online, and `mash prompt` sends a prompt that nobody answers. This is already so for every endpoint mash serves.
Options (b) and (c) extend it to SDK-hosted endpoints, whose answers mash refuses today. The replayer does not receive
the prompt, because only the endpoint's own credential may subscribe to its prompt subject, and cannot sign as the
endpoint. This ADR does not change or fix replay.

### Other places that read the field

| Place | What it does with the field | Needs a change under (b) |
| --- | --- | --- |
| `internal/sapsdk/discovery/discovery.go`, `Verify` | uses it in the signature check, then compares it | yes, the comparison |
| `internal/endpoint/s5hook.go`, `applyPresenceS5` (`who`, `status`) and `judgeAnswerS5` (`prompt`) | pass the metadata to `Verify` | no |
| `internal/endpoint/s5hook.go`, `sameVerifiedFields` | compares two directory records, not the registration | no |
| `internal/endpoint/directory.go`, `applyPresence` | the older path, used only when the check is switched off: signature only, no comparison | no |
| `internal/endpoint/service.go`, `Discover` | the older prompt path: matches the subject alone | no |
| `internal/endpoint/service.go`, registration | writes mash's own field, the owner | no |
| `mashctl endpoint list`, `show` and `status` | do not read registrations; they use the lease that `mash serve` holds | no |

An endpoint served by the SDK's host holds no mash lease, so `mashctl` does not show it as online under any option.

### Consequences

* Good, because `mash who` and `mash prompt` work with an SDK-hosted endpoint, as docs/sap.md says.
* Good, because the change is one comparison, with no change to what mash sends or to the SDK.
* Good, because a host that writes an unrelated owner is still refused and counted.
* Bad, because the owner field then has two accepted meanings, and a reader of raw registrations cannot tell which one
  a host used without looking at the subject.
* Bad, because replay, as described above, reaches SDK-hosted endpoints too.
* Neutral, because if Synadia later lets a host state its owner, the second value can be dropped by a new ADR.

### Confirmation

Nothing is built yet. The findings above come from reading the code at c898d9da and SDK v0.1.3, and from the evidence
in #2628; no fix has been run. If this is accepted, the change is confirmed by:

* `TestVerify`: the group is accepted; another value, another key, another account and another subject are refused.
  A group in the field with a signature made over the owner is refused.
* The negative tests of the S5 acceptance suite still refuse an unrelated owner, for `who` and for `prompt`.
* A run with the SDK's real host at a three-part address: `mash who` shows it online with no warning, and `mash prompt`
  gets its answer. The issue shows an answer to the SDK's own caller only, so mash's prompt must be tried.
* The same change corrects the text that says such an endpoint is refused: `spec/mash.json`, `spec/mash-mcp.json`, the
  reference pages made from them, and docs/sdk-mapping.md. docs/sap.md is checked against the run.

## Pros and Cons of the Options

### (a) Leave it and wait for Synadia

* Good, because there is nothing to build and the field keeps one meaning.
* Bad, because an endpoint that is up stays `offline`, with no date for an end to it.
* Bad, because docs/sap.md must then be corrected to say that such an endpoint cannot be found.

### (b) Accept the owner or the group

* Good, because both values are parts of the address the signature covers, so nothing unexplained is accepted.
* Good, because it accepts what SAP itself says the field holds.
* Bad, because of the two meanings above.

### (c) Stop comparing the field

* Good, because it is the simplest rule: the signed subject and the directory decide.
* Good, because it protects against an attacker as well as (b) does.
* Bad, because a host that writes a wrong owner is shown as online, and mash gives no sign of it, while other SAP tools
  that read the field see the wrong owner.
* Bad, because it gives up more of ADR 0188 than the problem needs.

## More Information

* Amends [ADR 0188](0188-under-s5-presence-also-checks-the-registration-account-and-owner-against-the-directory.md):
  only its line "`metadata.owner` equals the record's owner", and the consequence that follows from it.
* The field also counts in REQ-016 of the 0.6.0 SDK adoption contract, which asks for the owner to match. Accepting (b)
  or (c) departs from that wording.
* Issues: [#2628](https://github.com/bogworks/mash/issues/2628), [#1039](https://github.com/bogworks/mash/issues/1039).
