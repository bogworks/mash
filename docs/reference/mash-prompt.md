Generated from spec/*.json by go run ./scripts/refgen. Do not edit.

# mash prompt

Ask an endpoint a live question and wait for its answer. Not stored: if the
recipient is not there, it fails.

Release: 0.5.8. Group: Raw SAP.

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

## Examples

```text
mash prompt acme.demo.alice "are you there?"
```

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

## MCP tool

[`reply`](mcp-reply.md)

## What it replaces

Unchanged from 0.5.5. Only a verified sender that is a known endpoint is
accepted.
