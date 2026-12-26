package discovery

// VerifyView is Verify with its arguments spread out, the form in which internal/endpoint takes the verify step.
func VerifyView(subject string, metadata map[string]string, hasRecord bool, user, owner, account string) (string, bool) {
	return Verify(Registration{Subject: subject, Metadata: metadata},
		Directory{HasRecord: hasRecord, User: user, Owner: owner, Account: account})
}
