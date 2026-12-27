Generated from spec/*.json by go run ./scripts/refgen. Do not edit.

# mash prompt

Ask an endpoint a live question and wait for its answer. Not stored: if the
recipient is not there, it fails.

Release: 0.6.7. Group: Raw SAP.

## Usage

```text
mash prompt <address> <text> [options]
```

The global options of `mash` also apply: see [mash](mash.md#global-options).

## Arguments

| Argument | Required | Description |
| --- | --- | --- |
| `address` | yes | Who to ask. |
| `text` | yes | The question. |

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | It worked. |
| 1 | It failed; one line on stderr says why. |
| 2 | The command line was wrong; nothing was attempted. |

## Output

### As built

Stream: stdout. Exit code: 0.

```text
(what it prints today; unchanged in 0.5.6)
```

### A prompt that signing refuses

Stream: stderr. Exit code: 1.

```text
error: not sent: could not sign: your name is too long
```

### A prompt a peer refuses

Stream: stderr. Exit code: 1.

```text
error: prompt refused: 400 malformed Agent-Sender header
```

### A live prompt past a nonce cap

Stream: stderr. Exit code: 1.

```text
error: prompt refused: 401 too many recent prompts: try again shortly
```

### The connection is lost while the answer comes in

Stream: stderr. Exit code: 1.

```text
error: the connection was lost while the answer came in; part of it may be missing. The other side has the prompt and may have acted on it
```

### The connection is lost and no more of the answer comes

Stream: stderr. Exit code: 1.

```text
error: the connection was lost and no more of the answer came; part of it may be missing. The other side may have the prompt and may have acted on it
```

### The answering side could not confirm its answer

Stream: stderr. Exit code: 1.

```text
error: prompt refused: 503 the answer could not be confirmed as sent; it may be missing. The other side has the prompt and may have acted on it
```

### call_timeout runs out while it looks for the recipient

Stream: stderr. Exit code: 1.

```text
error: the time (call_timeout) ran out while looking for the recipient
```

### Interrupted after the prompt was sent

Stream: stderr. Exit code: 1.

```text
error: interrupted; the other side may still work on the prompt
```

### Interrupted before the prompt was sent

Stream: stderr. Exit code: 1.

```text
error: interrupted; the prompt was not sent
```

### mash prompt --help

Stream: stdout. Exit code: 0.

```text
Ask an endpoint a live question and wait for its answer. Not stored: if the
recipient is not there, it fails.

Usage:
  mash prompt <address> <text>

Arguments:
  address  Who to ask.
  text     The question.

Options:
  --endpoint <address>  Which endpoint to act as, as owner.group.name. Not
                        needed when only one is installed here.
  --creds <path>        The creds file to sign in with. Default: <config
                        folder>/<address>.creds.
  --server <url>        The server address. May be given more than once.
  --ca <path>           The certificate authority's certificate, when the server
                        uses its own.
  --config-dir <path>   The configuration folder. Default: ~/.config/mash.
  -h, --help            Show help for the command.
```

## MCP tool

[`reply`](mcp-reply.md)

## What it replaces

Unchanged from 0.5.5. Only a verified sender that is a known endpoint is
accepted.
