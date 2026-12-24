**Two `mashctl endpoint create` or `reissue` runs that write the same file now take turns.** Each holds a lock on
`PATH.lock` and writes nothing into it; a second run is told to run again later. A staged key or rotation marker
(`PATH.pending`) is removed only by the run it belongs to, once the file it wrote holds that key. A run that is refused
or fails keeps it and names it, and a run for another address or key refuses before anything changes
([#3059](https://github.com/bogworks/mash/issues/3059), [#3064](https://github.com/bogworks/mash/issues/3064)).
