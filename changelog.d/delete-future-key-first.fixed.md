**`mashctl endpoint delete` now changes nothing when it refuses a credential dated in the future.** Before, it could
first cancel an earlier key of the endpoint again, and then refuse.
([#2759](https://github.com/bogworks/mash/issues/2759))
