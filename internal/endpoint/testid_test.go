package endpoint

import (
	"time"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
)

// testID is one key in the two forms the endpoint holds: mash's own (for the signed Mash-* marks, which are not a SAP
// verb) and the SDK's. Sign and IDSig, the SAP signing, go through the SDK; the embedded identity gives the marks.
type testID struct {
	sap.Identity
	sdk sapsdk.Identity
}

// Sign is the SDK's header signing.
func (i testID) Sign(subject string, payload []byte, name string, now time.Time, nonce string) (sap.SenderHeader, error) {
	return i.sdk.Sign(subject, payload, name, now, nonce)
}

// IDSig is the SDK's id_sig signing.
func (i testID) IDSig(agent, owner, promptSubject string) (string, error) {
	return i.sdk.IDSig(agent, owner, promptSubject)
}

// newTestID builds the key from a user seed and its account.
func newTestID(seed []byte, account string) (testID, error) {
	old, err := sap.NewIdentity(seed, account)
	if err != nil {
		return testID{}, err
	}
	sid, err := sapsdk.NewIdentity(seed, account)
	if err != nil {
		return testID{}, err
	}
	return testID{Identity: old, sdk: sid}, nil
}

// testIDFromCreds reads the creds file at path.
func testIDFromCreds(path string) (testID, error) {
	old, sid, err := readIdentities(path)
	if err != nil {
		return testID{}, err
	}
	return testID{Identity: old, sdk: sid}, nil
}
