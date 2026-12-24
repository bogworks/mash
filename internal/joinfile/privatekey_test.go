package joinfile

import (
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
