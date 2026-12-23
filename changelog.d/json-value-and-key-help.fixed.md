**Two command-line slips now get the answer you would expect.** `--json` takes no value; when you write `--json=true`,
`mash` and `mashctl` now give that error as JSON wherever the option stands, so a script can always read it. And
`mash key help` prints the help of `mash key`, as `mash key --help` does, instead of failing.
([#2692](https://github.com/bogworks/mash/issues/2692), [#2693](https://github.com/bogworks/mash/issues/2693))
