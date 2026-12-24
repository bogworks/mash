**An existing creds or join file is saved and replaced, not refused.** A creds
or join file at the output path of `mashctl endpoint create` and `reissue` is
renamed to `<name>.bak.<time>` beside it (the time in UTC; a file is set to
mode 0600, a link is moved as a link) and the new file is written. When the
command succeeds, stderr says `backed up PATH to PATH.bak.TIME`; when it fails
after the rename, its error names the backup. A backup is never overwritten. At the output path, a directory (anything that is not a
file or a link to one), a file that cannot be read, and a private-key file (one
that holds an nkey seed or a PEM private key and is not a creds or join file)
are still refused, and a file that appears while the command runs is not
replaced. `reissue` without `--out` still refuses a creds file that is not the
endpoint's current one. A `PATH.pending` file may hold the only copy of
another endpoint's seed: `create` and `reissue` remove it only when the same run
made it or has finished with it, a `create` that is refused because the address
is taken or deleted names the file that stayed, and `reissue --public-key`
refuses when the file there is not a rotation marker. Only one run at a time
writes an output: `create` and `reissue` hold a lock on `PATH.lock`, a second
run waits up to 10 seconds and is then refused with nothing changed, and the
lock file stays beside the output
([ADR 0213](https://github.com/bogworks/mash/blob/main/docs/decisions/0213-protections-that-guard-only-the-person-are-warnings-and-private-keys-stay-protected.md)).
