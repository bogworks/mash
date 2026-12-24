**Two `mashctl endpoint create` or `reissue` runs that write the same file now take turns.** A second run is told to run
again later. The lock is kept in the config folder, so no file is added beside `--out`. A staged key or rotation marker
(`PATH.pending`) is removed by the run that wrote it when that run is refused before anything was recorded or sent, and
otherwise only once the output holds its key. A file of an earlier run, or one left by an unclear failure, is kept and
named, and a run for another address or key refuses before anything changes
([#3059](https://github.com/bogworks/mash/issues/3059), [#3064](https://github.com/bogworks/mash/issues/3064)).
