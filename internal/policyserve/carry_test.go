package policyserve

import (
	"context"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/listset"
)

// A stored copy that an unaccepted key signed gives its revocations to every record a write signs, and nothing else
// (#2805).
func TestWritesCarryRevocationsOfAWrongKeyCopy(t *testing.T) {
	writes := map[string]func(w *epWorld, iss *Issuer) (string, error){
		"add": func(w *epWorld, iss *Issuer) (string, error) {
			tok, _, err := iss.AddEndpoint(context.Background(), w.template)
			return tok, err
		},
		"revoke": func(_ *epWorld, iss *Issuer) (string, error) {
			u, _ := nkeys.CreateUser()
			return iss.Revoke(context.Background(), []string{pubOf(u)})
		},
		"sign": func(_ *epWorld, iss *Issuer) (string, error) {
			c, err := listset.Compile(listset.ListSet{Owner: "foo", Senders: []listset.SenderLists{{Sender: "foo.c.x"}},
				Switches: []listset.SwitchEntry{{Group: "foo.c", Verb: listset.Mail, Switch: listset.Closed},
					{Group: "foo.c", Verb: listset.Prompt, Switch: listset.Closed},
					{Group: "foo.c", Verb: listset.Status, Switch: listset.Closed},
					{Group: "foo.c", Verb: listset.Heartbeat, Switch: listset.Closed}}})
			if err != nil {
				return "", err
			}
			return iss.Sign(listset.Record{}, c)
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			w := newEpWorld(t)
			wrong, _ := nkeys.CreateOperator()
			u, _ := nkeys.CreateUser()
			other := jwt.NewAccountClaims(w.acct)
			extra := pubOf(newEndpointKey())
			other.SigningKeys.Add(extra)
			other.Revoke(pubOf(u))
			tok, err := other.Encode(wrong)
			if err != nil {
				t.Fatal(err)
			}
			cl := newMemCluster(w.start, "s1")
			cl.unknown = tok
			out, err := write(w, w.issuer(cl))
			if err != nil {
				t.Fatal(err)
			}
			got := decode(t, out)
			if got.Revocations[pubOf(u)] != other.Revocations[pubOf(u)] {
				t.Errorf("the wrong-key copy's revocation was not carried: %v", got.Revocations)
			}
			if got.SigningKeys.Contains(extra) {
				t.Error("the wrong-key copy's signing key was taken")
			}
		})
	}
}
