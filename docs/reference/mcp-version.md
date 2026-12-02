Generated from spec/*.json by go run ./scripts/refgen. Do not edit.

# MCP tool version

Print the version.

Release: 0.6.1. Command line equivalent: `mash version`.

## Structured result

The structured content of a successful result. The values are an example.

```json
{
  "version": "0.5.6",
  "commit": "3f9a41c2e0b7d5a1c4e08b2d77f3a95e1b6c4098",
  "plugin": "0.5.6",
  "features": []
}
```

## Text result

### Version

The call returns this text.

```text
mash v0.5.6 (3f9a41c)
```
