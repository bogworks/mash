package listset

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// signedAccount signs the account JWT for c the way the issue path does: one scoped signing key per template. It
// returns the token, the account's public key and the signing key of each group.
func signedAccount(t *testing.T, c *Compiled) (string, string, map[string]nkeys.KeyPair) {
	t.Helper()
	op, err := nkeys.CreateOperator()
	if err != nil {
		t.Fatal(err)
	}
	acct, err := nkeys.CreateAccount()
	if err != nil {
		t.Fatal(err)
	}
	apub, err := acct.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	claims := jwt.NewAccountClaims(apub)
	claims.Name = "size"
	signers := map[string]nkeys.KeyPair{}
	for _, tpl := range c.Templates {
		kp, err := nkeys.CreateAccount()
		if err != nil {
			t.Fatal(err)
		}
		pub, err := kp.PublicKey()
		if err != nil {
			t.Fatal(err)
		}
		signers[tpl.Group] = kp
		scope := jwt.NewUserScope()
		scope.Key = pub
		scope.Role = tpl.Group
		scope.Template.Permissions = tpl.Permissions
		claims.SigningKeys.AddScopedSigner(scope)
	}
	tok, err := claims.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	return tok, apub, signers
}

// signedUser signs the user JWT of u with its group's scoped key.
func signedUser(t *testing.T, u User, apub string, signers map[string]nkeys.KeyPair) string {
	t.Helper()
	a, reason := parseAddress(u.Sender)
	if reason != "" {
		t.Fatal(reason)
	}
	ukp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	upub, err := ukp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	uc := jwt.NewUserClaims(upub)
	uc.SetScoped(true) // as the issue path does: a scoped user carries no limits of its own
	uc.Name = u.Name
	uc.IssuerAccount = apub
	uc.Tags.Add(u.Tags...)
	tok, err := uc.Encode(signers[a.groupKey()])
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestCheckSignedUserAtTheLimit(t *testing.T) {
	_, c := lowerCompile(t, acmeFile())
	_, apub, signers := signedAccount(t, c)
	tok := signedUser(t, c.Users[0], apub, signers)
	exact := len(tok) + ConnectLineOverhead
	if ps := CheckSignedUser(c.Users[0].Sender, tok, []ServerLimits{{Server: "edge", MaxConnectLine: exact}}); len(ps) != 0 {
		t.Errorf("exactly at the limit refused: %v", ps)
	}
	ps := CheckSignedUser(c.Users[0].Sender, tok, []ServerLimits{{Server: "edge", MaxConnectLine: exact - 1}, {Server: "ok", MaxConnectLine: exact}})
	if len(ps) != 1 {
		t.Fatalf("one byte over: %v", ps)
	}
	want := fmt.Sprintf("sender %s, server \"edge\"", c.Users[0].Sender)
	if ps[0].Entry != want {
		t.Errorf("entry = %q, want %q", ps[0].Entry, want)
	}
	for _, s := range []string{fmt.Sprint(len(tok)), fmt.Sprint(ConnectLineOverhead), fmt.Sprint(exact - 1), "a group rule instead of a long list"} {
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

func TestCheckSignedAccountAtTheLimit(t *testing.T) {
	_, c := lowerCompile(t, acmeFile())
	tok, _, _ := signedAccount(t, c)
	if ps := CheckSignedAccount("acme", tok, len(c.Templates), []ServerLimits{{Server: "edge", MaxAccountJWT: len(tok)}}); len(ps) != 0 {
		t.Errorf("exactly at the limit refused: %v", ps)
	}
	ps := CheckSignedAccount("acme", tok, len(c.Templates), []ServerLimits{{Server: "edge", MaxAccountJWT: len(tok) - 1}, {Server: "b", MaxAccountJWT: len(tok)}})
	if len(ps) != 1 || ps[0].Entry != `account "acme", server "edge"` {
		t.Fatalf("one byte over: %v", ps)
	}
	for _, s := range []string{"signed account JWT", fmt.Sprintf("%d scoped signing keys", len(c.Templates)), fmt.Sprintf("is %d bytes", len(tok)), fmt.Sprintf("over the %d byte limit", len(tok)-1)} {
		if !strings.Contains(ps[0].Reason, s) {
			t.Errorf("reason %q lacks %q", ps[0].Reason, s)
		}
	}
	if ps := CheckSignedAccount("acme", strings.Repeat("x", DefaultMaxAccountJWT+1), 1, nil); len(ps) != 1 {
		t.Errorf("default over: %v", ps)
	}
}

// bigDenyFile is the acme story where alice denies n long-named dev endpoints; it returns the endpoints too.
func bigDenyFile(n int) (GroupFile, []string) {
	g := acmeFile()
	eps := append([]string{}, acmeEndpoints...)
	for i := 0; i < n; i++ {
		to := fmt.Sprintf("acme.dev.receiver%03dxxxxxxxxxxxxxxxx", i)
		eps = append(eps, to)
		g.Exceptions = append(g.Exceptions, FileException{From: "acme.ops.alice", To: to, Effect: ExceptionDeny})
	}
	return g, eps
}

func TestCheckSignedUserRefusesDenyExceptionsAndChangesNothing(t *testing.T) {
	g, eps := bigDenyFile(120)
	ls, err := Lower(g, eps)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	before := cloneCompiled(c)
	_, apub, signers := signedAccount(t, c)
	var alice, bob User
	for _, u := range c.Users {
		switch u.Sender {
		case "acme.ops.alice":
			alice = u
		case "acme.ops.bob":
			bob = u
		}
	}
	if len(alice.Tags) < 120 {
		t.Fatalf("alice has %d tags", len(alice.Tags))
	}
	tok := signedUser(t, alice, apub, signers)
	if len(tok)+ConnectLineOverhead <= DefaultMaxConnectLine {
		t.Fatalf("token %d bytes does not exceed %d; raise the exception count", len(tok), DefaultMaxConnectLine-ConnectLineOverhead)
	}
	ps := CheckSignedUser(alice.Sender, tok, nil)
	if len(ps) != 1 || !strings.Contains(ps[0].Entry, "acme.ops.alice") || !strings.Contains(ps[0].Reason, "group rule") {
		t.Errorf("alice: %v", ps)
	}
	// bob carries the deny sentinel only and fits.
	if ps := CheckSignedUser(bob.Sender, signedUser(t, bob, apub, signers), nil); len(ps) != 0 {
		t.Errorf("bob: %v", ps)
	}
	if !reflect.DeepEqual(c, before) {
		t.Error("the check changed the compiled value")
	}
	// The estimate refuses alice too.
	if ps := SizeCheck(c, nil); len(ps) != 1 || !strings.Contains(ps[0].Entry, "acme.ops.alice") {
		t.Errorf("SizeCheck: %v", ps)
	}
}

// The estimate and the real signed size agree for the same users and account, under a policy with deny tags and the
// NoDenyTag sentinel.
func TestSizeCheckEstimateMatchesSignedSize(t *testing.T) {
	g, eps := bigDenyFile(10)
	ls, err := Lower(g, eps)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	est, acctEst, err := measure(c)
	if err != nil {
		t.Fatal(err)
	}
	acctTok, apub, signers := signedAccount(t, c)
	const slack = 4
	if d := acctEst - len(acctTok); d < -slack || d > slack {
		t.Errorf("account estimate %d, signed %d", acctEst, len(acctTok))
	}
	for _, u := range c.Users {
		got := len(signedUser(t, u, apub, signers))
		if d := est[u.Sender] - got; d < -slack || d > slack {
			t.Errorf("%s: estimate %d, signed %d", u.Sender, est[u.Sender], got)
		}
	}
}

func TestCheckSignedAccountRefusesOverTheLimit(t *testing.T) {
	g := acmeFile()
	_, c := lowerCompile(t, g)
	before := cloneCompiled(c)
	tok, _, _ := signedAccount(t, c)
	servers := []ServerLimits{{Server: "tiny", MaxAccountJWT: 100}, {Server: "roomy"}}
	ps := CheckSignedAccount(c.Owner, tok, len(c.Templates), servers)
	if len(ps) != 1 || ps[0].Entry != `account "acme", server "tiny"` || !strings.Contains(ps[0].Reason, "over the 100 byte limit") {
		t.Errorf("problems = %v", ps)
	}
	if !reflect.DeepEqual(c, before) {
		t.Error("the check changed the compiled value")
	}
}
