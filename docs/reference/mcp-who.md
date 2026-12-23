Generated from spec/*.json by go run ./scripts/refgen. Do not edit.

# MCP tool who

List the endpoints you can see, and which are online.

Release: 0.6.1. Command line equivalent: `mash who`.

## Parameters

| Name | Type | Required | Description |
| --- | --- | --- | --- |
| `prefix` | string | no | Only endpoints under this owner (acme) or this owner and group (acme.demo), or the one endpoint with this full address. acme.\* and acme.demo.\* are accepted and mean the same as acme and acme.demo. |
| `online` | boolean | no | Only endpoints that are online. |
| `offline` | boolean | no | Only endpoints that are offline. |
| `role` | string | no | Only endpoints whose role contains this text. |
| `capability` | array of string | no | Only endpoints that have this capability. May be given more than once; all must be present. |
| `label` | array of string | no | Only endpoints with this label, as name or name=value. May be given more than once; all must match. |
| `wide` | boolean | no | More columns: role, host and description, where recorded. May pass 80 columns. |

## Structured result

The structured content of a successful result. The values are an example.

```json
{
  "endpoints": [
    {
      "address": "acme.demo.alice",
      "online": true,
      "role": "reviewer",
      "host": "myserver",
      "description": "reviews pull requests",
      "capability": [
        "review"
      ],
      "labels": {
        "team": "blue"
      }
    }
  ],
  "answers_not_verified": 0
}
```

## Text result

### Endpoints

The call returns this text.

```text
ADDRESS          STATE
acme.demo.alice  online
acme.demo.bob    offline
```

## Errors

### A prefix that is not part of an address

The call returns this text with `isError` set.

```text
error: Acme.Demo is not an owner, an owner.group or an address
hint: mash who --help
```

### A deleted endpoint here

The call returns this text with `isError` set.

```text
error: acme.demo.bob: this endpoint was deleted; its address cannot be used again
hint: mash doctor
```

## Notes

answers_not_verified is how many discovery answers this call could not verify.
An answer fails when its signature does not verify, when the address it names
has no record in the directory, when it carries a different key or account
than that record, or when its registration's owner is neither the owner nor
the group of its address. An answer that fails is counted here and does not
make its endpoint online: with no other valid answer the endpoint is listed as
offline, although it may be running. The count is for this call, whatever the
prefix. It is not an error: the endpoints listed are those with a valid
answer.
