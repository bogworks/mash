package main

import "github.com/bogworks/mash/internal/cliframe"

// unappliedRevocation is what delete and reissue say of a cancellation that every server answered OK and none applied
// (apply.Unapplied): head, the likely cause, the restart not to do and the repair. again is the command to run after it.
func unappliedRevocation(head, again string) *cliframe.Error {
	return cliframe.Failf("%s", head+`
  no server applied the cancellation
  the likely cause: the operator key in the key directory is not one
  the server trusts
  do not restart a server before the repair: it would load that record
  and refuse every endpoint of the account
  repair: put the server's operator key back in the key directory`).WithHint(again)
}
