**`--json=true` is now handled the same way in three more places.** `--json` takes no value. `mash hook --json=true`
now refuses it, does not run the hook, and exits 0. When `--json=true` is the value of another option, such as
`--role`, or one of the words of a `mash prompt`, a usage error on that line is now plain text, not JSON.
([#2831](https://github.com/bogworks/mash/issues/2831))
