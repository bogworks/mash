**`mash status --detail --json` says when the endpoint records are not signed.** Its `reason_code` is then
`records_unsigned`, so a program can tell this case from others without reading the sentence
([issue 3076](https://github.com/bogworks/mash/issues/3076)).
