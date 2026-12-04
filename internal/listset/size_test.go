package listset

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// signedEndpointUser signs the user JWT of e with its own scoped key, as the issue path does.
func signedEndpointUser(t *testing.T, e EndpointTemplate, apub string, signers map[string]nkeys.KeyPair) string {
	t.Helper()
	ukp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	upub, err := ukp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	uc := jwt.NewUserClaims(upub)
	uc.SetScoped(true) // a scoped user carries no limits of its own
	uc.Name = e.Name
	uc.IssuerAccount = apub
	tok, err := uc.Encode(signers[e.Sender])
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestCheckSignedUserAtTheLimit(t *testing.T) {
	_, c := lowerCompile(t, acmeFile())
	_, apub, signers := signedEndpointAccount(t, c, 0)
	e := c.Endpoints[0]
	tok := signedEndpointUser(t, e, apub, signers)
	exact := len(tok) + ConnectLineOverhead
	if ps := CheckSignedUser(e.Sender, tok, []ServerLimits{{Server: "edge", MaxConnectLine: exact}}); len(ps) != 0 {
		t.Errorf("exactly at the limit refused: %v", ps)
	}
	ps := CheckSignedUser(e.Sender, tok, []ServerLimits{{Server: "edge", MaxConnectLine: exact - 1}, {Server: "ok", MaxConnectLine: exact}})
	if len(ps) != 1 {
		t.Fatalf("one byte over: %v", ps)
	}
	want := fmt.Sprintf("sender %s, server \"edge\"", e.Sender)
	if ps[0].Entry != want {
		t.Errorf("entry = %q, want %q", ps[0].Entry, want)
	}
	for _, s := range []string{fmt.Sprint(len(tok)), fmt.Sprint(ConnectLineOverhead), fmt.Sprint(exact - 1)} {
		if !strings.Contains(ps[0].Reason, s) {
			t.Errorf("reason %q lacks %q", ps[0].Reason, s)
		}
	}
	// No servers: the default one, 4096 bytes.
	if ps := CheckSignedUser("acme.ops.alice", strings.Repeat("x", DefaultMaxConnectLine-ConnectLineOverhead), nil); len(ps) != 0 {
		t.Errorf("default at limit: %v", ps)
	}
	ps = CheckSignedUser("acme.ops.alice", strings.Repeat("x", DefaultMaxConnectLine-ConnectLineOverhead+1), nil)
	if len(ps) != 1 || !strings.Contains(ps[0].Entry, `server "default"`) {
		t.Errorf("default over: %v", ps)
	}
}

// The estimate and the real signed size agree for the same endpoints and account.
func TestSizeCheckEstimateMatchesSignedSize(t *testing.T) {
	c := endpointFixtures(t)["allow and deny"]
	m, err := measureEndpoints(c, 0)
	if err != nil {
		t.Fatal(err)
	}
	acctTok, apub, signers := signedEndpointAccount(t, c, 0)
	const slack = 4
	if d := m.account - len(acctTok); d < -slack || d > slack {
		t.Errorf("account estimate %d, signed %d", m.account, len(acctTok))
	}
	for _, e := range c.Endpoints {
		got := len(signedEndpointUser(t, e, apub, signers))
		if d := m.userSizes[e.Sender] - got; d < -slack || d > slack {
			t.Errorf("%s: estimate %d, signed %d", e.Sender, m.userSizes[e.Sender], got)
		}
	}
}
