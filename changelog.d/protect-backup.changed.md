**An existing config.json, creds or join file is saved and replaced, not
refused.** This covers a `config.json` that `mashctl init` cannot read (it is
not JSON, or a setting has the wrong type), and a creds or join file at the
output path of `mashctl endpoint create` and `reissue`. The old file is saved
beside it as `<name>.bak.<time>` (mode 0600, the time in UTC), stderr says
`backed up PATH to PATH.bak.TIME`, and the new file is written. A backup is
never overwritten. A `config.json` that is not JSON is replaced only when the
setup file or the key folder has a signing key, since the file may be the only
record of one; a `signing_key_pub` that is not an account public key is still
refused. At the output path, a directory (anything that is not a file or a link
to one), a file that cannot be read, and a private-key file (one that holds an
nkey seed or a PEM private key and is not a creds or join file) are still
refused, and a file that appears while the command runs is not replaced.
`reissue` without `--out` still refuses a creds file that is not the endpoint's
current one
([ADR 0213](https://github.com/bogworks/mash/blob/main/docs/decisions/0213-protections-that-guard-only-the-person-are-warnings-and-private-keys-stay-protected.md)).
