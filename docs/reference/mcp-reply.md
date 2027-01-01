Generated from spec/*.json by go run ./scripts/refgen. Do not edit.

# MCP tool reply

Answer a live prompt.

Release: 0.7.0. Command line equivalent: ``.

## Parameters

| Name | Type | Required | Description |
| --- | --- | --- | --- |
| `request_id` | string | yes | From the prompt event. |
| `text` | string | yes | Your answer. |
| `done` | boolean | no | End the answer. Default true; false sends a partial answer. |

## Structured result

The structured content of a successful result. The values are an example.

```json
{
  "answered": true,
  "done": true
}
```

## Text result

### Answered

The call returns this text.

```text
Answered.
```

## Errors

### No text

The call returns this text with `isError` set.

```text
error: text is required
```

### A part could not be confirmed as sent

The call returns this text with `isError` set.

```text
mash: this part of the answer could not be confirmed as sent; at its end the asker is told that the answer may be missing: nats: connection closed
```

### The end of the answer could not be confirmed as sent

The call returns this text with `isError` set.

```text
mash: the answer could not be confirmed as sent; it may be missing; the prompt has ended
```

### The answer ended without a confirmed end

The call returns this text with `isError` set.

```text
mash: the answer could not be confirmed as sent; it may be missing; the prompt has ended without a confirmed end
```

### The end of the answer was not sent

The call returns this text with `isError` set.

```text
mash: the end of the answer was not sent: nats: outbound buffer limit exceeded
```

### The answer is over the server's message size

The call returns this text with `isError` set.

```text
mash: the answer was not sent: nats: maximum payload exceeded
```

## Notes

The parameters and the result of a call that succeeds are those of 0.5.5. It
has no mash command of its own; it is the answering half of mash prompt.
