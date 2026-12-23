**`mashctl endpoint renew --json` now says why a renewal is not finished.** The answer has the reason in `error` and,
when there is one, the next command in `hint`, as every other failure with `--json` does.
([#2656](https://github.com/bogworks/mash/issues/2656))
