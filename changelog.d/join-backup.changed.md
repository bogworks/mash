**`mash join` saves what it overwrites.** A `config.json` it rewrites, and
the creds that `--replace` replaces, are first saved beside the file as
`<name>.bak.<time>` (mode 0600, the time in UTC), and stderr says
`backed up PATH to PATH.bak.TIME`. `--replace` with the creds already
installed writes nothing. A join that fails leaves the files as they were
and no backup.
