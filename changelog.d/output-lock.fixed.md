**Two `mashctl endpoint create` or `reissue` runs that write the same file now take turns.** A second run is told to run
again later. The lock is kept in the config folder, so no file is added beside `--out`. A staged key or rotation marker
(`PATH.pending`) is removed once the output holds its key; and a run that is refused and leaves nothing to finish
removes the `.pending` file it made. A `reissue` that another one overtook removes the `.pending` file of its own key.
Otherwise a file of an earlier run, or one left by an unclear failure, is kept and
named, with a hint that says the command that finishes or moves it aside, and a run for another address or key refuses before anything changes.
The hint for a kept file moves it aside and never removes it. `create --public-key` refuses beside another run's `.pending`
file, as `reissue` does. A run that wrote its file and could not remove `PATH.pending` fails and says so
([#3059](https://github.com/bogworks/mash/issues/3059), [#3064](https://github.com/bogworks/mash/issues/3064)).
