**A stopped `endpoint create` that had written its file is finished when the key's issue record is full.** It is refused
for no room only when a credential must be signed, as `reissue` already does. Its second look at the revocations has a
time limit of its own, and it does not count when the endpoint's lock was lost during it (`reissue` too).
([#3156](https://github.com/bogworks/mash/issues/3156))
