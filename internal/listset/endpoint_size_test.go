package listset

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// signedEndpointAccount signs the real account JWT of c the way the issue path would: one scoped key per endpoint, plus
// revocations revoked user keys. It returns the token and the signing key of each sender. An account the
// library refuses as too large has no token: a filler just over the cap, whatever its size, stands for it.
func signedEndpointAccount(t *testing.T, c *Compiled, revocations int) (string, string, map[string]nkeys.KeyPair) {
	t.Helper()
	op, claims, apub, err := newAccountClaims()
	if err != nil {
		t.Fatal(err)
	}
	signers := map[string]nkeys.KeyPair{}
	for _, e := range c.Endpoints {
		kp, pub, err := scopedKey()
		if err != nil {
			t.Fatal(err)
		}
		signers[e.Sender] = kp
		addEndpointSigner(claims, e, pub)
	}
	for i := 0; i < revocations; i++ {
		kp, err := nkeys.CreateUser()
		if err != nil {
			t.Fatal(err)
		}
		pub, _ := kp.PublicKey()
		if claims.Revocations == nil {
			claims.Revocations = jwt.RevocationList{}
		}
		claims.Revocations.Revoke(pub, time.Now())
	}
	tok, err := claims.Encode(op)
	if errors.Is(err, jwt.ErrTokenTooLarge) {
		return strings.Repeat("x", jwt.MaxTokenSize+1), apub, signers
	}
	if err != nil {
		t.Fatal(err)
	}
	return tok, apub, signers
}

// synthEndpoints is n endpoints of one group, names ep0001..., templates identical but for the name.
func synthEndpoints(n int) *Compiled {
	c := &Compiled{Owner: "acme"}
	for i := 1; i <= n; i++ {
		name := fmt.Sprintf("ep%04d", i)
		own := "acme.ops." + name
		var p jwt.Permissions
		p.Pub.Allow.Add("agents.mail.acme.dev.*", "agents.prompt.acme.dev.*", "agents.status.acme.*.*", "agents.heartbeat."+own, "$JS.API.>")
		p.Sub.Allow.Add("_INBOX.acme.acme_ops_"+name+".>", "agents.prompt."+own, "agents.status."+own, "$SRV.>")
		c.Endpoints = append(c.Endpoints, EndpointTemplate{Sender: own, Name: name, Permissions: p})
	}
	return c
}

func endpointFixtures(t *testing.T) map[string]*Compiled {
	out := map[string]*Compiled{}
	for _, name := range []string{"acme", "allow and deny"} {
		c, err := Compile(endpointVariants(t)[name])
		if err != nil {
			t.Fatal(err)
		}
		out[name] = c
	}
	return out
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func TestMeasureEndpointsMatchesSignedAccount(t *testing.T) {
	for name, c := range endpointFixtures(t) {
		for _, rev := range []int{0, 5} {
			t.Run(fmt.Sprintf("%s/%d revocations", name, rev), func(t *testing.T) {
				tok, _, _ := signedEndpointAccount(t, c, rev)
				es, err := MeasureEndpoints(c, rev, 0)
				if err != nil {
					t.Fatal(err)
				}
				if abs(es.AccountBytes-len(tok)) > 4 {
					t.Errorf("estimate %d, signed %d", es.AccountBytes, len(tok))
				}
				if es.Endpoints != len(c.Endpoints) || es.Revocations != rev || es.Limit != DefaultMaxAccountJWT {
					t.Errorf("fields: %+v", es)
				}
				if es.MaxPerEndpoint < es.AvgPerEndpoint || es.CeilingWorst > es.Ceiling || es.BaseBytes <= 0 {
					t.Errorf("fields: %+v", es)
				}
			})
		}
	}
}

func TestSizeCheckAtTheLimit(t *testing.T) {
	c := endpointFixtures(t)["acme"]
	es, err := MeasureEndpoints(c, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	exact := es.AccountBytes
	if ps := SizeCheck(c, 0, []ServerLimits{{Server: "edge", MaxAccountJWT: exact}}); len(ps) != 0 {
		t.Errorf("exactly at the limit refused: %v", ps)
	}
	if ps := SizeCheck(c, 0, nil); len(ps) != 0 {
		t.Errorf("default server refused: %v", ps)
	}
	ps := SizeCheck(c, 0, []ServerLimits{{Server: "edge", MaxAccountJWT: exact - 1}, {Server: "ok", MaxAccountJWT: exact}})
	if len(ps) != 1 || ps[0].Entry != `account "acme", server "edge"` {
		t.Fatalf("one byte over: %v", ps)
	}
	for _, s := range []string{fmt.Sprint(exact), fmt.Sprintf("%d endpoints", len(c.Endpoints)), "0 revocation entries",
		fmt.Sprintf("over the %d byte limit", exact-1), "endpoints fit at this size", "fewer exceptions, or fewer endpoints; an account holds one key per endpoint"} {
		if !strings.Contains(ps[0].Reason, s) {
			t.Errorf("reason %q lacks %q", ps[0].Reason, s)
		}
	}

	// The default server: a list that cannot fit the 1 MiB cap is refused under the name "default".
	big := synthEndpoints(3000)
	ps = SizeCheck(big, 0, nil)
	if len(ps) != 1 || ps[0].Entry != `account "acme", server "default"` {
		t.Fatalf("default over: %v", ps)
	}
	if r := ps[0].Reason; !strings.Contains(r, "3000 endpoints") || !strings.Contains(r, "endpoints fit at this size") {
		t.Errorf("default over: %q", r)
	}

	// The signed token is the authority, with the same boundary.
	tok, _, _ := signedEndpointAccount(t, c, 0)
	if ps := CheckSignedAccountWrite("acme", tok, len(c.Endpoints), 0, []ServerLimits{{Server: "edge", MaxAccountJWT: len(tok)}}); len(ps) != 0 {
		t.Errorf("signed at limit refused: %v", ps)
	}
	ps = CheckSignedAccountWrite("acme", tok, len(c.Endpoints), 3, []ServerLimits{{Server: "edge", MaxAccountJWT: len(tok) - 1}})
	if len(ps) != 1 || !strings.Contains(ps[0].Reason, fmt.Sprintf("%d endpoints and 3 revocation entries", len(c.Endpoints))) ||
		strings.Contains(ps[0].Reason, "scoped signing keys") {
		t.Errorf("signed over: %v", ps)
	}
	if ps := CheckSignedAccountWrite("acme", strings.Repeat("x", DefaultMaxAccountJWT+1), 1, 0, nil); len(ps) != 1 {
		t.Errorf("default over: %v", ps)
	}
}

func TestMeasureEndpointsCeiling(t *testing.T) {
	// Pick a limit in the middle of the 25-endpoint bucket so a byte of base64 rounding cannot move the ceiling.
	const k = 25
	one, err := MeasureEndpoints(synthEndpoints(1), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	real25, _, _ := signedEndpointAccount(t, synthEndpoints(k), 0)
	limit := len(real25) + one.AvgPerEndpoint/2
	if limit < 5000 || limit > 100000 {
		t.Fatalf("limit %d is not small", limit)
	}
	es, err := MeasureEndpoints(synthEndpoints(40), 0, limit)
	if err != nil {
		t.Fatal(err)
	}
	if es.Ceiling != k || es.CeilingWorst > k {
		t.Fatalf("ceiling = %d (worst %d), want %d: %+v", es.Ceiling, es.CeilingWorst, k, es)
	}
	fit, _, _ := signedEndpointAccount(t, synthEndpoints(es.Ceiling), 0)
	over, _, _ := signedEndpointAccount(t, synthEndpoints(es.Ceiling+1), 0)
	if len(fit) > limit || len(over) <= limit {
		t.Errorf("real sizes: %d endpoints = %d, %d endpoints = %d, limit %d", es.Ceiling, len(fit), es.Ceiling+1, len(over), limit)
	}
}

func TestMeasureEndpointsRevocations(t *testing.T) {
	c := synthEndpoints(10)
	const limit = 60000
	plain, err := MeasureEndpoints(c, 0, limit)
	if err != nil {
		t.Fatal(err)
	}
	rev, err := MeasureEndpoints(c, 100, limit)
	if err != nil {
		t.Fatal(err)
	}
	if rev.Ceiling >= plain.Ceiling || rev.Revocations != 100 || rev.AccountBytes <= plain.AccountBytes {
		t.Errorf("plain %+v, revoked %+v", plain, rev)
	}
	tok, _, _ := signedEndpointAccount(t, c, 100)
	ps := SizeCheck(c, 100, []ServerLimits{{Server: "edge", MaxAccountJWT: len(tok) - 50}})
	if len(ps) != 1 || !strings.Contains(ps[0].Reason, "10 endpoints and 100 revocation entries") {
		t.Errorf("revocations not counted: %v", ps)
	}
}

func TestSizeCheckChangesNothingAndSorts(t *testing.T) {
	c := endpointFixtures(t)["allow and deny"]
	before := cloneEndpoints(c)
	servers := []ServerLimits{{Server: "zeta", MaxAccountJWT: 100, MaxConnectLine: 100}, {Server: "alpha", MaxAccountJWT: 100, MaxConnectLine: 100}}
	ps := SizeCheck(c, 2, servers)
	if !reflect.DeepEqual(c, before) {
		t.Error("SizeCheck modified its input")
	}
	if len(ps) != 2*(len(c.Endpoints)+1) {
		t.Fatalf("problems = %d: %v", len(ps), ps)
	}
	for i := 1; i < len(ps); i++ {
		if ps[i-1].Entry > ps[i].Entry {
			t.Errorf("not sorted at %d: %q > %q", i, ps[i-1].Entry, ps[i].Entry)
		}
	}
	if _, err := MeasureEndpoints(c, 2, 0); err != nil || !reflect.DeepEqual(c, before) {
		t.Errorf("MeasureEndpoints: %v, or modified its input", err)
	}
}

func TestSizeCheckUserConnectLine(t *testing.T) {
	c := endpointFixtures(t)["acme"]
	_, apub, signers := signedEndpointAccount(t, c, 0)
	e := c.Endpoints[0]
	ukp, _ := nkeys.CreateUser()
	upub, _ := ukp.PublicKey()
	uc := jwt.NewUserClaims(upub)
	uc.SetScoped(true)
	uc.Name = e.Name
	uc.IssuerAccount = apub
	tok, err := uc.Encode(signers[e.Sender])
	if err != nil {
		t.Fatal(err)
	}
	exact := len(tok) + ConnectLineOverhead
	if ps := SizeCheck(c, 0, []ServerLimits{{Server: "edge", MaxConnectLine: exact}}); len(ps) != 0 {
		t.Errorf("exactly at the connect line refused: %v", ps)
	}
	ps := SizeCheck(c, 0, []ServerLimits{{Server: "edge", MaxConnectLine: exact - 1}})
	if len(ps) == 0 {
		t.Fatal("one byte over not refused")
	}
	if want := fmt.Sprintf("sender %s, server \"edge\"", e.Sender); !containsEntry(ps, want) {
		t.Errorf("no problem %q in %v", want, ps)
	}
	if ps := SizeCheck(c, 0, []ServerLimits{{Server: "tiny", MaxConnectLine: 10}}); len(ps) != len(c.Endpoints) {
		t.Errorf("tiny connect line: %d problems for %d senders", len(ps), len(c.Endpoints))
	}
}

func containsEntry(ps []Problem, entry string) bool {
	for _, p := range ps {
		if p.Entry == entry {
			return true
		}
	}
	return false
}
