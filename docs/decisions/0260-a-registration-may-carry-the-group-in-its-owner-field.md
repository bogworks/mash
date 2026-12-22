---
status: accepted
date: 2026-12-22
decision-makers: Randy Bias (mash maintainer), 22 Dec 2026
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

At c898d9da, [docs/sap.md](../sap.md) promises the opposite: create `alice/sdk/reviewer`, run the SDK agent with
owner `sdk`, and mash finds it. Those steps end in the refusal. Correcting the page is
[#2630](https://github.com/bogworks/mash/issues/2630).

There is one exception. When an address has the same word as owner and group, such as `acme.acme.bob`, the host writes
the value mash expects. In a run, `mash who` listed such an endpoint as `online` and `mash prompt` got its answer.

## Decision Drivers

* An endpoint that is up should not be shown as offline.
* Nobody without an endpoint's private key may make mash accept a registration of their own making for it.
* No change to the SAP Go SDK or to the SAP protocol. Raising the field with Synadia is the maintainer's to do.
* mash's documentation and its behavior should agree.

## Considered Options

* (a) Leave the check as it is and wait for Synadia.
* (b) Also accept the address's group in the owner field, with every other check unchanged (chosen).
* (c) Stop comparing the field, and rely on the signed subject.

## Decision Outcome

Chosen: option (b). The maintainer's words: "mash accepts the owner or the group in that field. No SDK or protocol
change."

`Verify` accepts a registration when the `owner` field is the record's owner or the group in the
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
| `mash who`, SDK-hosted endpoint that is up and signs its registration, with a group that is not the owner's name | `offline`, and `warning: 1 discovery answer could not be verified` | `online`, no warning | `online`, no warning |
| `mash prompt` to it | `error: acme.ops.bob is not online (no SAP registration answered)` | the prompt is sent | the prompt is sent |
| `mash who` and `mash prompt`, `owner` field names something else | refused, as above | refused, as above | accepted; the odd value is not shown |
| `mash who`, SDK-hosted endpoint whose host was given no signer | `offline`, with the warning | the same as (a) | the same as (a) |
| Endpoints served by mash | no change | no change | no change |
| New for someone who holds the endpoint's key | nothing | nothing they could not do by writing the owner | may also sign any owner value and be accepted |
| New for another endpoint of the same owner | nothing | can replay an SDK-hosted endpoint's answer (below) | the same as (b) |
| New for an endpoint of another owner | nothing | nothing: it can collect an answer but not deliver it | the same as (b) |
| New for a NATS user of the account that mash did not make, with broad rights | nothing | can replay the answer, and receive and answer the prompts (below) | the same as (b) |

### Replay

A registration's signature has no time in it, so an old answer can be sent again. mash already has this limit for the
endpoints it serves (the "Fake presence" row of the [threat model](../security/threat-model.md)). Options (b) and (c)
extend it to SDK-hosted endpoints, whose answers mash refuses today. This ADR does not fix it. We ran these cases on
c898d9da with an endpoint mash serves:

* **Who can collect an answer.** Any endpoint in the account, also one of another owner. It asks with a reply subject
  under `$SRV.`, where every endpoint may publish and subscribe.
* **Who can deliver it.** Only someone who may publish to the asker's reply inbox: an endpoint of the same owner, or a
  user with broader rights. The server refused the endpoint of another owner.
* **What a person sees.** `mash who` lists the stopped endpoint as `online` with no warning. `mash prompt` sends the
  prompt and fails with `prompt: no reply chunk within 1m0s: nats: no responders available for request`.
* **How long a copy lasts.** As long as the directory record keeps that key and account. A copy taken before the
  endpoint restarted was still accepted. Copies of an SDK host's answers collected before (b) ships would be accepted
  once it does.
* **Who receives the prompt.** Not another endpoint, as long as every user has the permissions mash gives
  (`internal/admin/permissions.go`): only the endpoint's own credential may subscribe to its prompt subject. mash does
  not check at run time that every user of the account is limited in this way. A user given broad rights by hand
  replayed the answer, received the prompt and answered it. `mash prompt` printed that answer and exited 0, because
  replies to a prompt are not signed.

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

* Good, because `mash who` and `mash prompt` work with an SDK-hosted endpoint that signs its registration.
* Good, because the change is one comparison, with no change to what mash sends or to the SDK.
* Good, because a host that writes an unrelated owner is still refused and counted.
* Bad, because the owner field then has two accepted meanings, and a reader of raw registrations cannot tell which one
  a host used without looking at the subject.
* Bad, because replay, as described above, reaches SDK-hosted endpoints too, including answers collected before the
  change.
* Bad, because an SDK host that was given no signer stays `offline`: its registration has no signature to check.
* Neutral, because if Synadia later lets a host state its owner, the second value can be dropped by a new ADR.

### Confirmation

This record was accepted before the change was built. The refusal and the replay cases above were run in a container with the
`mash` binary built from c898d9da, a real nats-server with mash's own permissions and no TLS, and the SDK's host v0.1.3
at a three-part address. The signed host was up and answered a direct request, and mash refused it. The rest comes from
reading the code. The change is confirmed by:

* `TestVerify`: the group is accepted; another value, another key, another account and another subject are refused.
  A group in the field with a signature made over the owner is refused.
* The negative tests of the S5 acceptance suite still refuse an unrelated owner, for `who` and for `prompt`.
* A run with the SDK's real host at a three-part address: `mash who` shows it online with no warning, and `mash prompt`
  gets its answer.
* The same change corrects the text that says such an endpoint is refused: `spec/mash.json`, `spec/mash-mcp.json`, the
  reference pages made from them, docs/sdk-mapping.md, docs/troubleshooting.md (the "could not be verified" section) and
  docs/sap.md (the departure and its Security section).

## Pros and Cons of the Options

### (a) Leave it and wait for Synadia

* Good, because there is nothing to build and the field keeps one meaning.
* Good, because there is a workaround: an address with the same word as owner and group.
* Bad, because the workaround takes the group away from its use, and an endpoint that already exists needs a new address
  and so a new mailbox.
* Bad, because any other SDK-hosted endpoint that is up stays `offline`, with no date for an end to it.
* Bad, because mash's documentation must keep saying that such an endpoint cannot be found without the workaround.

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
* It also departs from one of ADR 0188's drivers, "A registration under another owner token must not mark this owner's
  endpoint online", in one case: when the address's group has the same name as another owner. For `acme.zeta.bob`, a
  registration that says `zeta` would be accepted, also where `zeta` is an owner of its own. It is still signed with the
  key of `acme.zeta.bob` and marks only that endpoint online.
* The field also counts in REQ-016 of the 0.6.0 SDK adoption contract, which asks for the owner to match. Accepting (b)
  or (c) departs from that wording.
* Issues: [#2628](https://github.com/bogworks/mash/issues/2628), [#2630](https://github.com/bogworks/mash/issues/2630),
  [#1039](https://github.com/bogworks/mash/issues/1039).
