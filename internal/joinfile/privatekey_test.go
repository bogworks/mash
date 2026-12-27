package joinfile

import (
	"strings"
	"testing"

	"github.com/nats-io/nkeys"
)

// A seed of either algorithm is a private key: an Ed25519 one and a post-quantum (ML-DSA) one, of any kind.
func TestBarePrivateKeyCountsEverySeed(t *testing.T) {
	for _, alg := range []nkeys.Alg{nkeys.AlgEd25519, nkeys.AlgMLDSA44, nkeys.AlgMLDSA65} {
		for _, prefix := range []nkeys.PrefixByte{nkeys.PrefixByteUser, nkeys.PrefixByteAccount, nkeys.PrefixByteOperator} {
			kp, err := nkeys.CreatePairWithAlg(prefix, alg)
			if err != nil {
				t.Fatal(err)
			}
			seed, err := kp.Seed()
			if err != nil {
				t.Fatal(err)
			}
			pub, err := kp.PublicKey()
			if err != nil {
				t.Fatal(err)
			}
			if !BarePrivateKey([]byte("# my key\n" + string(seed) + "\n")) {
				t.Errorf("%v, prefix %v: a seed is not counted as a private key", alg, prefix)
			}
			if BarePrivateKey([]byte(pub + "\n")) {
				t.Errorf("%v, prefix %v: a public key is counted as a private key", alg, prefix)
			}
		}
	}
}

// A file with a creds file's user-JWT block is a creds file, also when the JWT in it no longer decodes. A seed or a
// PEM key without that block, or with a marker alone, is still a bare private key.
func TestBarePrivateKeyCountsAUserJWTBlockAsCreds(t *testing.T) {
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := kp.Seed()
	if err != nil {
		t.Fatal(err)
	}
	seed := "-----BEGIN USER NKEY SEED-----\n" + string(raw) + "\n------END USER NKEY SEED------\n"
	block := "-----BEGIN NATS USER JWT-----\ndamaged!\n------END NATS USER JWT------\n"
	pem := "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"
	for name, tc := range map[string]struct {
		text string
		bare bool
	}{
		"damaged creds":        {block + "\n" + seed, false},
		"damaged creds, CRLF":  {strings.ReplaceAll(block+"\n"+seed, "\n", "\r\n"), false},
		"seed":                 {seed, true},
		"PEM key":              {pem, true},
		"begin marker alone":   {"-----BEGIN NATS USER JWT-----\n" + seed, true},
		"account JWT and seed": {strings.ReplaceAll(block, "USER", "ACCOUNT") + seed, true},
		"block named in prose": {"see BEGIN NATS USER JWT and END NATS USER JWT\n" + seed, true},
	} {
		if got := BarePrivateKey([]byte(tc.text)); got != tc.bare {
			t.Errorf("%s: bare private key %v, want %v", name, got, tc.bare)
		}
	}
}
