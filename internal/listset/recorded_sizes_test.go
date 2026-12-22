package listset

import (
	"fmt"
	"strings"
	"testing"
)

// compiledAtScale compiles n endpoints, spread over four groups with 4 to 14 character names, with the real compiler
// and a real group policy (the acme rules plus rules reaching a qa and an infra group). The result is ordered
// round-robin across the groups, so any prefix of it is a mix of all four, and a prefix is a valid Compiled: a template
// depends on its group's rules, not on the other endpoints.
func compiledAtScale(t *testing.T, n int) *Compiled {
	t.Helper()
	groups := []string{"ops", "dev", "qa", "infra"}
	stems := []string{"alice", "bob", "carol", "dave-laptop", "build", "reviewer", "erin-workstation", "ci"}
	var addrs []string
	for i := 0; i < n; i++ {
		num := fmt.Sprint(i)
		stem := stems[i%len(stems)]
		if room := 14 - len(num); len(stem) > room {
			stem = stem[:room]
		}
		name := stem + num
		addrs = append(addrs, "acme."+groups[i%len(groups)]+"."+name)
	}
	g := acmeFile()
	g.Rules = append(g.Rules,
		FileRule{Verbs: []Verb{Mail}, From: "dev", To: "qa"},
		FileRule{Verbs: []Verb{Mail, Prompt}, From: "infra", To: "ops"})
	ls, err := Lower(g, addrs)
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}
	c, err := Compile(ls)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if len(c.Endpoints) != n {
		t.Fatalf("compiled %d endpoints, want %d", len(c.Endpoints), n)
	}
	by := map[string][]EndpointTemplate{}
	for _, e := range c.Endpoints {
		by[strings.Split(e.Sender, ".")[1]] = append(by[strings.Split(e.Sender, ".")[1]], e)
	}
	out := &Compiled{Owner: c.Owner}
	for i := 0; len(out.Endpoints) < n; i++ {
		for _, g := range groups {
			if l := by[g]; i < len(l) {
				out.Endpoints = append(out.Endpoints, l[i])
			}
		}
	}
	return out
}

func firstN(c *Compiled, n int) *Compiled {
	return &Compiled{Owner: c.Owner, Endpoints: c.Endpoints[:n]}
}

// signedFits is the largest n in [lo, hi] (lo must fit) whose real signed account, with rev(n) revocations, is within the default
// limit.
func signedFits(t *testing.T, c *Compiled, lo, hi int, rev func(n int) int) int {
	t.Helper()
	if tok, _, _ := signedEndpointAccount(t, firstN(c, lo), rev(lo)); len(tok) > DefaultMaxAccountJWT {
		t.Fatalf("%d endpoints already exceed the cap; the search window is wrong", lo)
	}
	for lo < hi {
		mid := (lo + hi + 1) / 2
		tok, _, _ := signedEndpointAccount(t, firstN(c, mid), rev(mid))
		if len(tok) <= DefaultMaxAccountJWT {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

// TestRecordedAccountLimit is AT-019's recorded measurement: on the built code and the real 1 MiB cap, the size of an
// endpoint, how many fit, how many fit once migrated (one revocation for each endpoint), and the 10% warning.
func TestRecordedAccountLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("signs accounts of up to 900 endpoints, about 15 s")
	}
	const pool = 900
	c := compiledAtScale(t, pool)

	es, err := MeasureEndpoints(c, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if es.Limit != DefaultMaxAccountJWT || DefaultMaxAccountJWT != 1<<20 {
		t.Fatalf("limit = %d, DefaultMaxAccountJWT = %d, want both 1048576", es.Limit, DefaultMaxAccountJWT)
	}
	t.Logf("per endpoint: average %d bytes, largest %d bytes; base %d bytes", es.AvgPerEndpoint, es.MaxPerEndpoint, es.BaseBytes)
	if es.AvgPerEndpoint <= 0 || es.MaxPerEndpoint < es.AvgPerEndpoint {
		t.Fatalf("avg %d, max %d: want 0 < avg <= max", es.AvgPerEndpoint, es.MaxPerEndpoint)
	}

	// Count at the cap, on real signed accounts.
	ceiling := es.Ceiling
	atCap := signedFits(t, c, ceiling-25, min(ceiling+25, pool), func(int) int { return 0 })
	t.Logf("count at the cap: estimate %d, real signed %d (worst-case size gives %d)", ceiling, atCap, es.CeilingWorst)
	if atCap >= pool {
		t.Fatalf("a pool of %d fits the cap; enlarge the pool", pool)
	}
	if abs(atCap-ceiling) > ceiling/50 { // the average over the pool is not the average of the prefix that fits
		t.Errorf("estimated ceiling %d disagrees with the real signed count %d by more than 2%%", ceiling, atCap)
	}
	tok, _, _ := signedEndpointAccount(t, firstN(c, atCap), 0)
	if ps := CheckSignedAccountWrite("acme", tok, atCap, 0, nil); len(ps) != 0 {
		t.Errorf("%d endpoints (%d bytes) refused by CheckSignedAccountWrite: %v", atCap, len(tok), ps)
	}
	tok, _, _ = signedEndpointAccount(t, firstN(c, atCap+1), 0)
	if ps := CheckSignedAccountWrite("acme", tok, atCap+1, 0, nil); len(ps) != 1 {
		t.Errorf("%d endpoints (%d bytes, over %d) not refused by CheckSignedAccountWrite: %v", atCap+1, len(tok), DefaultMaxAccountJWT, ps)
	}

	// Count once migrated: one revocation entry for each endpoint.
	est := 0
	for lo, hi := 0, pool; lo < hi; {
		mid := (lo + hi + 1) / 2
		m, err := MeasureEndpoints(firstN(c, mid), mid, 0)
		if err != nil {
			t.Fatal(err)
		}
		if m.AccountBytes <= DefaultMaxAccountJWT {
			lo = mid
		} else {
			hi = mid - 1
		}
		est = lo
	}
	migrated := signedFits(t, c, est-25, est+25, func(n int) int { return n })
	t.Logf("count once migrated (one revocation each): real signed %d, estimate %d", migrated, est)
	if abs(migrated-est) > 1 {
		t.Errorf("estimated migrated count %d disagrees with the real signed count %d by more than 1", est, migrated)
	}
	if migrated >= atCap {
		t.Errorf("migrated count %d is not below the unmigrated count %d", migrated, atCap)
	}
	if migrated < 400 {
		t.Errorf("migrated count %d is below 400, but the docs say a NATS account holds up to 400 endpoints under a policy", migrated)
	}
	tok, _, _ = signedEndpointAccount(t, firstN(c, migrated), migrated)
	if ps := CheckSignedAccountWrite("acme", tok, migrated, migrated, nil); len(ps) != 0 {
		t.Errorf("%d endpoints and %d revocations (%d bytes) refused: %v", migrated, migrated, len(tok), ps)
	}
	tok, _, _ = signedEndpointAccount(t, firstN(c, migrated+1), migrated+1)
	if ps := CheckSignedAccountWrite("acme", tok, migrated+1, migrated+1, nil); len(ps) != 1 {
		t.Errorf("%d endpoints and %d revocations (%d bytes) not refused: %v", migrated+1, migrated+1, len(tok), ps)
	}

	t.Logf("RECORDED: at the 1 MiB cap an endpoint costs about %d bytes (largest %d); %d endpoints fit; %d fit once migrated",
		es.AvgPerEndpoint, es.MaxPerEndpoint, atCap, migrated)

	// The 10% warning: room of 10% of the ceiling or more does not warn, one endpoint fuller does.
	room := (atCap + 9) / 10 // smallest room with room*10 >= ceiling
	at := EndpointSize{Ceiling: atCap, Limit: DefaultMaxAccountJWT, Endpoints: atCap - room, AccountBytes: DefaultMaxAccountJWT - room*es.AvgPerEndpoint}
	if w, ok := at.FullWarning("acme"); ok {
		t.Errorf("room %d of ceiling %d (10%% or more) warned: %q", room, atCap, w)
	}
	at.Endpoints, at.AccountBytes = atCap-room+1, at.AccountBytes+es.AvgPerEndpoint
	if w, ok := at.FullWarning("acme"); !ok {
		t.Errorf("room %d of ceiling %d (under 10%%) did not warn", room-1, atCap)
	} else {
		t.Logf("%s", w)
	}
}
