Generated from spec/*.json by go run ./scripts/refgen. Do not edit.

# MCP tool send

Send mail to another endpoint. Two arguments are required: address (who to
send to, owner.group.name) and message (the text). Choose the kind for what
you need from the recipient: blocker (you cannot continue without them),
question (you need an answer) and task (you are asking them to do something;
the default) wake an idle recipient that has mash's wake channel on; result
(the outcome of something they asked for) does so only when it is a reply,
with reply_to set, to a blocker, question or task they sent; otherwise, and
for fyi (information, no answer needed), the message arrives with the
recipient's next turn. Use urgent only for what cannot wait: it interrupts.
When you answer a message, set reply_to to its number so the recipient sees
which one. When you pass a message on, set relay to its number and include in
your message what the recipient needs: relay sends a signed link, not the
message itself. Do not send a reply that only acknowledges. A reply marked
question that asks nothing is sent as fyi. Use id when you retry after a
timeout, so the message is not delivered twice.

Release: 0.7.0. Command line equivalent: `mash send`.

## Parameters

| Name | Type | Required | Description |
| --- | --- | --- | --- |
| `address` | string | yes | The recipient: owner.group.name, as the who tool lists it. |
| `message` | string | yes | The text of the mail. |
| `kind` | string | no | What sort of message this is. blocker, question and task wake an idle recipient that has mash's wake channel on; a result does so only when it is a reply (reply_to set) to one of those from the recipient; otherwise, and for fyi, the message arrives with its next turn. Default: task. One exception: a reply (reply_to set) marked question whose text has no question mark and is at most 280 characters asks nothing, so it is sent as fyi and the output says so. One of: blocker, question, task, result, fyi. |
| `urgent` | boolean | no | Deliver at once, into a running turn where the agent host allows it. |
| `reply_to` | integer | no | The number of the message in your inbox that this answers. Signed, so the recipient can trust the link. |
| `relay` | integer | no | The number of a message in your inbox that this passes on. Signed, so the recipient can trust the link. Only the link travels, not that message's text: put what the recipient needs in your own message. |
| `id` | string | no | A key of your own. A second send with the same key to the same address within two minutes stores nothing new, so a retry cannot deliver twice. |

## Structured result

The structured content of a successful result. The values are an example.

```json
{
  "to": "acme.demo.alice",
  "number": 42,
  "kind": "task",
  "urgent": false,
  "duplicate": false,
  "retagged": false
}
```

## Text result

### Sent

The call returns this text.

```text
Mail sent (number 42 in acme.demo.alice's inbox)
```

## Errors

### An address in another form

The call returns this text with `isError` set.

```text
error: acme_demo_alice is not an address; write it as acme.demo.alice
hint: mash send --help
```

### No such endpoint

The call returns this text with `isError` set.

```text
error: no endpoint acme.demo.alise
hint: mash who
```

### The recipient's inbox is unavailable

The call returns this text with `isError` set.

```text
error: the mailbox of acme.demo.alice takes no mail at the moment; nothing was sent
hint: mash who
```

### No credentials here

The call returns this text with `isError` set.

```text
error: acme.demo.bob has no credentials here: ~/.config/mash/acme.demo.bob.creds is missing
hint: mash doctor
```

### A deleted endpoint here

The call returns this text with `isError` set.

```text
error: acme.demo.bob: this endpoint was deleted; its address cannot be used again
hint: mash doctor
```

### Not signed in

The call returns this text with `isError` set.

```text
error: acme.demo.bob cannot sign in: the server refused its credentials
hint: mash doctor
```

### In a session whose credentials file now holds another key

The call returns this text with `isError` set.

```text
error: this endpoint has new credentials; restart this session to send
```

### A send that signing refuses

The call returns this text with `isError` set.

```text
error: not sent: could not sign: your name is too long
```
