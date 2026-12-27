**A refusal for a deleted address no longer says to make a new key or to run another command for it.** This covers a
key that is revoked or cannot be signed, and a full issue record. The message says that the address was deleted and
cannot be used again, and the hint only moves the `.pending` file aside, or there is none.
([ADR 0318](https://github.com/bogworks/mash/blob/main/docs/decisions/0318-a-refusal-for-a-deleted-address-names-no-new-key.md))
