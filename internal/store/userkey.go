package store

import "github.com/nats-io/nkeys"

// UserKey reports whether k is a user key that mash can have made: an Ed25519 user public key (U, then 55 base32
// characters). The key library takes other kinds too, so a key name that a server gives is judged by this.
func UserKey(k string) bool {
	return len(k) == 56 && k[0] == 'U' && nkeys.IsValidPublicUserKey(k)
}
