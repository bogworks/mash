package policyview

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/sap"
)

// TestShapesTheSDKRefusesAreRefused: the responder reads Agent-Sender with the SAP SDK's strict parser and gives it
// every value (ADR 0173). Each header here has a signature that is good for the request, by a key the directory lists.
func TestShapesTheSDKRefusesAreRefused(t *testing.T) {
	r := newRig(t)
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	user, _ := kp.PublicKey()
	r.users[user] = "r.o.a"
	account := r.callers["r.o.a"].id.Account
	body := []byte(`{"op":"show"}`)
	n := 0
	// signed is a header value by kp for body, with ts as given; extra is JSON members put before the others.
	signed := func(ts, extra string) string {
		n++
		nonce := fmt.Sprintf("strict-%d", n)
		sum := sha256.Sum256(body)
		sig, err := kp.Sign([]byte("AGENT-SENDER-V1\n" + account + "\n" + user + "\n" + Subject("r") + "\n" + ts + "\n" +
			nonce + "\n" + hex.EncodeToString(sum[:]) + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf(`{%s"v":1,"account":%q,"user":%q,"sub":%q,"ts":%q,"nonce":%q,"sig":%q}`,
			extra, account, user, Subject("r"), ts, nonce, base64.RawURLEncoding.EncodeToString(sig))
	}
	utc := r.now.UTC().Format(time.RFC3339)
	offset := r.now.In(time.FixedZone("", 2*60*60)).Format(time.RFC3339)
	for _, c := range []struct {
		name   string
		values []string
		want   string // the error text; empty for an answer
	}{
		{"one good value", []string{signed(utc, "")}, ""},
		{"two values, the first good", []string{signed(utc, ""), "{}"}, ErrSignatureRequired},
		{"two good values", []string{signed(utc, ""), signed(utc, "")}, ErrSignatureRequired},
		{"a field appears twice", []string{signed(utc, `"account":"other",`)}, ErrSignatureRequired},
		{"time not in UTC", []string{signed(offset, "")}, ErrSignatureRequired},
		{"name too long", []string{signed(utc, `"name":"`+strings.Repeat("n", 65)+`",`)}, ErrSignatureRequired},
		{"control character in name", []string{signed(utc, `"name":"a\u0007b",`)}, ErrSignatureRequired},
		{"header too long", []string{signed(utc, `"x":"`+strings.Repeat("x", 2048)+`",`)}, ErrSignatureRequired},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := nats.NewMsg(Subject("r"))
			m.Data = body
			m.Header[sap.HeaderName] = c.values
			resp := r.do(t, m)
			if got := errorOf(resp); got != c.want {
				t.Fatalf("error %q, want %q", got, c.want)
			}
			if c.want == "" {
				var v ShowReply
				if err := json.Unmarshal(resp, &v); err != nil || v.Sender != "r.o.a" {
					t.Fatalf("sender %q (%v), want r.o.a: %s", v.Sender, err, resp)
				}
			}
		})
	}
}
