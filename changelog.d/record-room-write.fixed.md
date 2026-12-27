**A key whose issue record cannot take a new entry is refused before anything changes.** A damaged entry could stop
the write after `mashctl endpoint reissue` had already started, and it then said that the endpoint may be partly
reissued. ([#3191](https://github.com/bogworks/mash/issues/3191))
