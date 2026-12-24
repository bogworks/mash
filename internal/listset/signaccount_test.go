package listset

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// The size of a token over the cap is the one the library measured, which its error text gives, whatever the type of
// the operator key: the types differ in the length of their signatures (#2578, #2840).
func TestOverCapSizeIsTheLibrarysOwn(t *testing.T) {
	for _, alg := range []nkeys.Alg{nkeys.AlgEd25519, nkeys.AlgMLDSA44} {
		t.Run(fmt.Sprint(alg), func(t *testing.T) {
			op, err := nkeys.CreatePairWithAlg(nkeys.PrefixByteOperator, alg)
			if err != nil {
				t.Fatal(err)
			}
			_, claims, _, err := newAccountClaims()
			if err != nil {
				t.Fatal(err)
			}
			claims.Description = strings.Repeat("d", 1_000_000)
			_, err = SignAccount(claims, op)
			var over *OverCapError
			if !errors.As(err, &over) || !errors.Is(err, jwt.ErrTokenTooLarge) {
				t.Fatalf("over the cap: %v", err)
			}
			var size int
			if _, serr := fmt.Sscanf(err.Error(), "token size %d exceeds", &size); serr != nil {
				t.Fatalf("no size in the library's words %q: %v", err, serr)
			}
			if over.Bytes != size || size <= jwt.MaxTokenSize {
				t.Errorf("size %d, the library measured %d", over.Bytes, size)
			}
		})
	}
}

// One endpoint whose template alone is over the library's cap is measured, not refused by the encoding.
func TestMeasureEndpointsOneTemplateOverTheCap(t *testing.T) {
	deny := make(jwt.StringList, 40_000)
	for i := range deny {
		deny[i] = fmt.Sprintf("agents.mail.acme.dev.someone-%06d", i)
	}
	e := EndpointTemplate{Sender: "acme.dev.alice", Name: "alice"}
	e.Permissions.Pub.Deny = deny
	s, err := MeasureEndpoints(&Compiled{Owner: "acme", Endpoints: []EndpointTemplate{e}}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if s.AccountBytes <= jwt.MaxTokenSize {
		t.Errorf("account size %d, want over %d", s.AccountBytes, jwt.MaxTokenSize)
	}
}
