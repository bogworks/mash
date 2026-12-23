**`mashctl doctor` names a missing owner in the same words as every other command.** Its `config` row now says
`config.json has no "owner"`, or, when there is no config.json, where an owner can be set
([issue 2741](https://github.com/bogworks/mash/issues/2741)). More long messages also fold at 80 columns as intended:
East Asian wide characters and emoji count as two columns in the messages `mashctl endpoint` prints, a setup file whose
path has spaces in it stays whole on its own line, and creating an endpoint that already exists says so even when
`--out` names a file after it ([issue 2744](https://github.com/bogworks/mash/issues/2744),
[issue 2732](https://github.com/bogworks/mash/issues/2732)).
