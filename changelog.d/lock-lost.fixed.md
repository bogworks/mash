**`mashctl endpoint delete`, `reissue` and `renew` stop at once when another administrator takes the endpoint over.**
Before, a cancellation of a key that was already running could go on for up to 25 seconds beside the other command. A
command that hangs no longer keeps the endpoint locked after its time has ended, and a lost answer on a slow connection
no longer makes a command stop that still holds its lock
([issue 3095](https://github.com/bogworks/mash/issues/3095)).
