**Two commands `mashctl` suggests are now usable as printed.** When `endpoint create` or `reissue` cannot read the CA
file, the suggested command keeps your `--server` values and asks for another `--ca` file. A folder name that
contains `; ` no longer splits a suggested command over several lines.
([#2973](https://github.com/bogworks/mash/issues/2973))
