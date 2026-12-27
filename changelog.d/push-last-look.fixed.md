**A cancellation of a key is no longer sent when the endpoint's lock was lost just before.** `mashctl endpoint delete`,
`reissue` and `renew` now look once more right before they send it. When a server stops answering, a read that is
running when the lock is lost also ends sooner ([issue 3286](https://github.com/bogworks/mash/issues/3286)).
