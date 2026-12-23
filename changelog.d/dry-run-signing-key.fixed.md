**`mashctl endpoint create` and `reissue` with `--dry-run` now refuse when the signing key cannot be used**, with the
same message as the real run, in place of saying the change would be made. `mashctl help init` now explains the setup
file, as `mashctl init --help` does. ([#2728](https://github.com/bogworks/mash/issues/2728))
