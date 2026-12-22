# mash and the Synadia Agent Protocol

mash registers each endpoint as a Synadia Agent Protocol (SAP) 0.3 agent. This page states where mash departs from SAP and what that means for finding mash endpoints. For a shorter version, see [mash and SAP: the differences](guide/mash-vs-sap.md). The decision is [ADR 0145](decisions/0145-an-endpoint-address-is-owner-group-instance-and-0-5-5-is-a-hard-cut-with-no-migration-in-mash.md).

## The subject shape

Every endpoint has four subjects:

```text
agents.<verb>.<owner>.<group>.<instance>
```

The verbs are `prompt`, `status`, `hb` and `mail`. `prompt`, `status` and `hb` are SAP's. `mail` is mash's addition: it carries durable messages, which SAP does not define.

The three slots after the verb are the endpoint's address:

- `owner`: who the endpoint belongs to.
- `group`: a set of endpoints under one owner. There is no default group.
- `instance`: one endpoint in the group. SAP calls this slot `instance`, and so do the subject and the service metadata below. Everywhere else mash's documents call the same token the endpoint's `name`, and an address is `owner.group.name`.

For `alice.dev.design`, the mail subject is `agents.mail.alice.dev.design`.

Each of the three tokens follows one rule:

- Lower-case letters, digits and hyphens.
- Starts with a letter.
- Does not end with a hyphen and has no `--`.
- 1 to 32 characters.

The whole address, `owner.group.name` with its two dots, is at most 64 characters.

The flat key joins the tokens with underscores: `alice_dev_design`. Tokens never contain an underscore, so the flat key maps back to one address. These are keyed by the flat key:

- the directory record
- the lease
- the issue record
- the inbox stream, named `inbox-alice_dev_design`
- the retired-key ledger

The creds file keeps the dots: `alice.dev.design.creds`.

## The departure

SAP says the first slot after the verb SHOULD name the harness. mash does not follow that. It puts the owner there. The harness is still reported, in the service metadata `agent`, whose value is `claude-code`.

Consequence for discovery:

- A wildcard on the first slot, such as `agents.mail.claude-code.>`, finds no mash endpoint.
- Discovery by the SAP service name does. mash registers the service name `agents`, so `$SRV.INFO.agents` lists mash endpoints.
- The service metadata carries `owner`, `group` and `instance` (the name), so a caller reads who each endpoint is from the reply.
- mash takes an endpoint's address from its prompt subject alone, `T3.T4.T5` as the subject carries them, and never from the metadata. The three tokens must pass mash's token rule (lower-case letters, digits and single dashes, at most 32 characters, starting with a letter). `who` and `prompt` then accept the registration only when its `id_sig` verifies and its key, account and `owner` are the ones mash's directory holds for that address.
- **An agent run by the SAP Go SDK's host is found only when its address has the same word as owner and group.** The host writes the fourth token (`T4`, mash's group) in the metadata `owner`, where mash expects the third, and it has no setting for this. When the two differ, `mash who` lists the agent as `offline` and counts its answer under `discovery answers could not be verified`, and `mash prompt` stops with `is not online (no SAP registration answered)`, although the agent is running ([#2628](https://github.com/bogworks/mash/issues/2628)). Until that is fixed, make an address such as `alice.alice.reviewer`: `mashctl endpoint create alice/alice/reviewer`, then run the SDK agent with subject token `alice`, owner `alice` and name `reviewer`, signing with that endpoint's credentials.
- The T3.T4.T5 space is shared; NATS subscribe permissions, not discovery, decide who answers a prompt.

This is a documented change in what one slot means. The subject keeps its shape and its five tokens. SAP's protocol and the SAP Go SDK are not changed.

### Security

`mash who` can show a stopped endpoint as online. A registration's signature has no time in it, so another endpoint of the same owner can keep the answer X gave while it ran and send it again after X has stopped. `mash who` then lists X as `online` with no warning, and `mash prompt` sends the prompt and fails with `no reply chunk`. With the permissions mash gives an endpoint, the other endpoint cannot receive X's prompts. It cannot sign as X either, so an answer it makes up itself is refused. An endpoint of another owner can also collect X's answer, but the server does not let it deliver the copy to you. A NATS user you make by hand with broader permissions can do more: if it may subscribe to `agents.prompt.>` and publish to reply inboxes, it can also receive X's prompts and answer them, and `mash prompt` prints that answer. Give every user in the account only the permissions it needs.

## Service metadata

mash registers these keys on the `agents` service:

| Key | Holds |
|---|---|
| `agent` | The harness: `claude-code`. |
| `owner` | The owner token, `alice`. |
| `group` | The group token, `dev`. |
| `instance` | The instance token, `design`. |
| `session` | The endpoint's flat key, `alice_dev_design`. |
| `protocol_version` | The SAP version, `0.3`. |
| `user_nkey` | The public key of the endpoint's NATS user. |
| `account` | The public key of the NATS account the endpoint belongs to. |
| `id_sig` | A signature over the user key, account, agent, owner and prompt subject, which readers use to check that the record is the endpoint's own. |
| `mail_subject` | The endpoint's mail subject. |

The `prompt` endpoint adds its own metadata: `max_payload`, `attachments_ok` and `min_sender_trust`. Its `max_payload` is `32KB` (32768 bytes), the most text the endpoint accepts. SAP counts the whole request on the wire, so a request within it never has more text than that.

## The reply-inbox prefix

An endpoint's reply-inbox prefix is `_INBOX.<owner>.<flat key>`. For `alice.dev.design` it is `_INBOX.alice.alice_dev_design`.

The endpoint's permissions are:

- It subscribes only to `_INBOX.alice.alice_dev_design.>`. Replies meant for it stay private to it.
- It publishes replies only to `_INBOX.alice.>`. An endpoint of another owner can neither answer nor forge into an inbox of `alice`.

Inside one owner, endpoints can still publish to each other's reply subjects. ADR 0145 records this until a later release adds a policy.

The prefix is where mash's use of NATS request and reply differs from a stock client. A stock client uses `_INBOX.` followed by a random token. mash's connections use the prefix above.

## What did not change

The SAP verbs `prompt`, `status` and `hb`, and the service name `agents`, are as in SAP 0.3.
