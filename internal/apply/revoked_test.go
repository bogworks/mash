package apply

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
)

// The revocation read and the server set check both refuse a set they have not seen whole.
func TestKeyRevocationCoversEveryServer(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	_, apub, _ := ks.Account()
	u := userKey(t)
	clean := fk.token
	ac := jwt.NewAccountClaims(apub)
	ac.Revocations = jwt.RevocationList{}
	ac.Revocations.Revoke(u, time.Unix(1_700_000_000, 0))
	revoked, err := ac.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	two := ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
	p := RevokeParams{Keys: ks, Resolver: fk, Servers: 2}
	fk.servers = two

	// one copy lacks the revocation and one has it: revoked, whichever server answers first
	for _, all := range [][]string{{clean, revoked}, {revoked, clean}} {
		fk.all = all
		if got, err := KeyRevocation(context.Background(), p, u); err != nil || !got.Any || !got.Own {
			t.Fatalf("mixed copies %d: %+v %v", len(all), got, err)
		}
	}
	// every copy clean
	fk.all = []string{clean, clean}
	if got, err := KeyRevocation(context.Background(), p, u); err != nil || got != (KeyRevocationTimes{}) {
		t.Fatalf("clean: %+v %v", got, err)
	}
	if err := CheckServerSet(context.Background(), p); err != nil {
		t.Fatalf("clean: %v", err)
	}
	// both reads refuse what follows
	refused := func(p RevokeParams) (errs []error) {
		got, err := KeyRevocation(context.Background(), p, u)
		if got != (KeyRevocationTimes{}) {
			t.Errorf("an answer beside the refusal: %+v", got)
		}
		return []error{err, CheckServerSet(context.Background(), p)}
	}
	// a silent server: refuse, even though the one that answered is clean
	fk.all = []string{clean}
	for _, err := range refused(p) {
		if err == nil || !strings.Contains(err.Error(), "only 1 of 2") {
			t.Fatalf("silent: %v", err)
		}
	}
	// a server with no JWT
	fk.all = []string{clean, ""}
	for _, err := range refused(p) {
		if err == nil {
			t.Fatal("a server holding no JWT was read as clean")
		}
	}
	// an unverifiable copy (another account's)
	other := userKey(t)
	bad, _ := jwt.NewAccountClaims(other).Encode(op)
	fk.all = []string{clean, bad}
	for _, err := range refused(p) {
		if err == nil {
			t.Fatal("an unverifiable copy was skipped")
		}
	}
	// an incomplete set: --servers says 3 but two replied
	fk.all = []string{clean, clean}
	p3 := p
	p3.Servers = 3
	for _, err := range refused(p3) {
		if err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Fatalf("incomplete set: %v", err)
		}
	}
	// a refused server set
	fk.serversErr = fmt.Errorf("%w: too many", ErrServerSetRefused)
	for _, err := range refused(p) {
		if !errors.Is(err, ErrServerSetRefused) {
			t.Fatalf("refused set: %v", err)
		}
	}
	if fk.pushes != 0 {
		t.Fatal("a read pushed")
	}
}

func TestKeyRevocationIsTheLatestAndEarliestCopy(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	_, apub, _ := ks.Account()
	u := userKey(t)
	clean := fk.token
	at := func(unix int64) string {
		ac := jwt.NewAccountClaims(apub)
		ac.Revocations = jwt.RevocationList{}
		ac.Revocations.Revoke(u, time.Unix(unix, 0))
		tok, err := ac.Encode(op)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
	p := RevokeParams{Keys: ks, Resolver: fk, Servers: 2}
	fk.all = []string{at(1_700_000_000), at(1_700_000_500)}
	got, err := KeyRevocation(context.Background(), p, u)
	if err != nil || !got.Any || !got.All || got.Latest.Unix() != 1_700_000_500 || got.Earliest.Unix() != 1_700_000_000 {
		t.Fatalf("two revoking copies: %+v %v", got, err)
	}
	fk.all = []string{clean, at(1_700_000_000)}
	if got, err = KeyRevocation(context.Background(), p, u); err != nil || !got.Any || got.All || got.Latest.Unix() != 1_700_000_000 || !got.Earliest.IsZero() {
		t.Fatalf("one revoking copy: %+v %v", got, err)
	}
	fk.all = []string{clean, clean}
	if got, err = KeyRevocation(context.Background(), p, u); err != nil || got.Any || got.All {
		t.Fatalf("clean copies: %+v %v", got, err)
	}
	fk.all = []string{clean}
	if _, err = KeyRevocation(context.Background(), p, u); err == nil {
		t.Fatal("a silent server was read as clean")
	}
}

// KeyRevocation judges the records servers apply beside the stored copies.
func TestKeyRevocationReadsTheAppliedRecords(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	_, apub, _ := ks.Account()
	u := userKey(t)
	clean := fk.token
	at := func(unix int64) string {
		ac := jwt.NewAccountClaims(apub)
		ac.Revocations = jwt.RevocationList{}
		ac.Revocations.Revoke(u, time.Unix(unix, 0))
		tok, err := ac.Encode(op)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2, Servers: []ServerRef{{ID: "ID1", Name: "s1"}, {ID: "ID2", Name: "s2"}}}
	p := RevokeParams{Keys: ks, Resolver: fk, Servers: 2}
	read := func(stored []string, applied map[string]Applied) (KeyRevocationTimes, error) {
		fk.all, fk.applied = stored, applied
		return KeyRevocation(context.Background(), p, u)
	}
	loaded := func(tok string) Applied { return Applied{JWT: tok} }
	old, later := at(1_700_000_000), at(1_700_000_500)

	// a server applies a record older than the stored ones, without the revocation
	got, err := read([]string{old, old}, map[string]Applied{"ID1": loaded(clean), "ID2": loaded(old)})
	if err != nil || !got.Any || got.All || !got.Earliest.IsZero() || got.Latest.Unix() != 1_700_000_000 {
		t.Fatalf("applied without the revocation: %+v %v", got, err)
	}
	// an entry only in an applied record is the key's own
	got, err = read([]string{clean, clean}, map[string]Applied{"ID1": loaded(old), "ID2": loaded(clean)})
	if err != nil || !got.Own || got.All || got.Latest.Unix() != 1_700_000_000 {
		t.Fatalf("only applied: %+v %v", got, err)
	}
	// a server applies a later revocation than any stored copy
	got, err = read([]string{old, old}, map[string]Applied{"ID1": loaded(later), "ID2": loaded(old)})
	if err != nil || !got.All || got.Latest.Unix() != 1_700_000_500 || got.Earliest.Unix() != 1_700_000_000 {
		t.Fatalf("applied with a later revocation: %+v %v", got, err)
	}
	// a server that has not loaded the account has no applied record
	got, err = read([]string{old, old}, map[string]Applied{"ID1": {NotLoaded: true}, "ID2": {NotLoaded: true}})
	if err != nil || !got.All || got.Latest.Unix() != 1_700_000_000 {
		t.Fatalf("unloaded servers: %+v %v", got, err)
	}
	// a silent listed server, though enough others answered
	if _, err = read([]string{old, old}, map[string]Applied{"ID1": loaded(old), "OTHER": loaded(old)}); err == nil || !strings.Contains(err.Error(), "server s2 did not answer") {
		t.Fatalf("silent listed server: %v", err)
	}
	// a server that answers with an error
	if _, err = read([]string{old, old}, map[string]Applied{"ID1": loaded(old), "ID2": {Name: "s2", Err: "boom"}}); err == nil || !strings.Contains(err.Error(), "server s2 could not report") {
		t.Fatalf("erroring server: %v", err)
	}
	// an applied record that does not verify
	if _, err = read([]string{old, old}, map[string]Applied{"ID1": loaded(old), "ID2": loaded("not-a-jwt")}); err == nil {
		t.Fatal("an unverifiable applied record was skipped")
	}
	// fewer answers than expected, though every listed server answered
	fk.servers.Servers = []ServerRef{{ID: "ID1", Name: "s1"}}
	if _, err = read([]string{old, old}, map[string]Applied{"ID1": loaded(old)}); err == nil || !strings.Contains(err.Error(), "only 1 of 2") {
		t.Fatalf("short: %v", err)
	}
	// CheckServerSet, a quick check, does not ask for the applied records
	fk.all, fk.applied = []string{clean, clean}, map[string]Applied{"ID1": loaded(later)}
	counted := &lookupCounter{fake: fk}
	if err := CheckServerSet(context.Background(), RevokeParams{Keys: ks, Resolver: counted, Servers: 2}); err != nil || counted.applied != 0 {
		t.Fatalf("CheckServerSet: %v, %d applied", err, counted.applied)
	}
}

// A listed server silent in the account lookup is named, and the answer stays a refusal.
func TestKeyRevocationNamesTheServerSilentInTheLookup(t *testing.T) {
	ks, fk := setup(t)
	u := userKey(t)
	fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2, Servers: []ServerRef{{ID: "ID1", Name: "s1"}, {ID: "ID2", Name: "s2"}}}
	fk.all = []string{fk.token}
	p := RevokeParams{Keys: ks, Resolver: fk, Servers: 2}
	for _, c := range []struct {
		name    string
		applied map[string]Applied
		want    string
	}{
		{"one silent", map[string]Applied{"ID1": {NotLoaded: true}},
			"refusing: server s2 did not answer the account record request, and only 1 of 2 servers answered the account lookup"},
		// the record request is answered by all: the short lookup is still refused, with no name to give
		{"all answer the record request", map[string]Applied{"ID1": {NotLoaded: true}, "ID2": {NotLoaded: true}},
			"only 1 of 2 servers answered the account lookup; mashctl will not write"},
	} {
		fk.applied = c.applied
		got, err := KeyRevocation(context.Background(), p, u)
		if err == nil || !strings.Contains(err.Error(), c.want) || got != (KeyRevocationTimes{}) {
			t.Errorf("%s: %+v %v", c.name, got, err)
		}
		// CheckServerSet keeps its count text
		if err := CheckServerSet(context.Background(), p); err == nil || !strings.Contains(err.Error(), "only 1 of 2") || strings.Contains(err.Error(), "server s2") {
			t.Errorf("%s: CheckServerSet: %v", c.name, err)
		}
	}
}

// revocationsRead is KeyRevocation of a user key over two stored copies, each with the given entries (by key, or
// jwt.All), and no server that has loaded the account.
func revocationsRead(t *testing.T, one, two func(u string) map[string]int64) KeyRevocationTimes {
	t.Helper()
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	_, apub, _ := ks.Account()
	u := userKey(t)
	for _, entries := range []func(string) map[string]int64{one, two} {
		ac := jwt.NewAccountClaims(apub)
		ac.Revocations = jwt.RevocationList{}
		for k, at := range entries(u) {
			ac.Revocations.Revoke(k, time.Unix(at, 0))
		}
		tok, err := ac.Encode(op)
		if err != nil {
			t.Fatal(err)
		}
		fk.all = append(fk.all, tok)
	}
	fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
	got, err := KeyRevocation(context.Background(), RevokeParams{Keys: ks, Resolver: fk, Servers: 2}, u)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestKeyRevocationCountsTheAccountWideEntry(t *testing.T) {
	all := func(string) map[string]int64 { return map[string]int64{jwt.All: 1_700_000_000} }
	got := revocationsRead(t, all, all)
	if !got.Any || !got.All || got.Latest.Unix() != 1_700_000_000 || got.Earliest.Unix() != 1_700_000_000 {
		t.Fatalf("%+v", got)
	}
}

func TestKeyRevocationTakesTheLaterOfTheKeyAndAccountWideEntries(t *testing.T) {
	for name, at := range map[string][2]int64{"account-wide later": {100, 500}, "key later": {500, 100}} {
		both := func(u string) map[string]int64 { return map[string]int64{u: at[0], jwt.All: at[1]} }
		got := revocationsRead(t, both, both)
		if !got.All || got.Latest.Unix() != 500 || got.Earliest.Unix() != 500 {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestKeyRevocationAccountWideOnOneServer(t *testing.T) {
	all := func(string) map[string]int64 { return map[string]int64{jwt.All: 1_700_000_000} }
	none := func(string) map[string]int64 { return nil }
	got := revocationsRead(t, all, none)
	if !got.Any || got.All || got.Latest.Unix() != 1_700_000_000 || !got.Earliest.IsZero() {
		t.Fatalf("%+v", got)
	}
}

// Own says a copy has an entry for the key itself; the account-wide entry alone does not make it so.
func TestKeyRevocationOwn(t *testing.T) {
	const at = 1_700_000_000
	own := func(u string) map[string]int64 { return map[string]int64{u: at} }
	all := func(string) map[string]int64 { return map[string]int64{jwt.All: at} }
	both := func(u string) map[string]int64 { return map[string]int64{u: at, jwt.All: at + 1} }
	none := func(string) map[string]int64 { return nil }
	for name, c := range map[string]struct {
		one, two func(string) map[string]int64
		own      bool
	}{
		"own entry":            {own, own, true},
		"account-wide only":    {all, all, false},
		"both":                 {both, both, true},
		"own entry on one":     {all, own, true},
		"no entry on any copy": {none, none, false},
	} {
		if got := revocationsRead(t, c.one, c.two); got.Own != c.own {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// The stored copies are collected over the full window: with the expected count the two fast replies would end the
// lookup before the slow server whose copy revokes the key.
func TestKeyRevocationSeesASlowCopyBehindAnExtraReply(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	_, apub, _ := ks.Account()
	u := userKey(t)
	ac := jwt.NewAccountClaims(apub)
	ac.Revocations = jwt.RevocationList{}
	ac.Revocations.Revoke(u, time.Unix(1_700_000_000, 0))
	slow, err := ac.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
	w := &windowed{fake: fk, copies: []string{fk.token, fk.token, slow}}
	got, err := KeyRevocation(context.Background(), RevokeParams{Keys: ks, Resolver: w, Servers: 2}, u)
	if err != nil || !got.Any || got.All || got.Latest.Unix() != 1_700_000_000 {
		t.Fatalf("%+v %v (asked %v)", got, err, w.asked)
	}
}

// A reply that was refused may have been the copy that revokes the key.
func TestKeyRevocationRefusesPartialRepliesWithError(t *testing.T) {
	ks, fk := setup(t)
	fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
	r := &partial{fake: fk, copies: []string{fk.token, fk.token}, err: errors.New("refused reply")}
	_, err := KeyRevocation(context.Background(), RevokeParams{Keys: ks, Resolver: r, Servers: 2}, userKey(t))
	if err == nil || !strings.Contains(err.Error(), "refused reply") {
		t.Fatalf("got %v, want the refusal", err)
	}
}

// The quick read stops at the expected number of replies; KeyRevocation waits the full window.
func TestKeyRevocationQuickStopsAtTheExpectedReplies(t *testing.T) {
	ks, fk := setup(t)
	fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
	u := userKey(t)
	for _, c := range []struct {
		read func(context.Context, RevokeParams, string) (KeyRevocationTimes, error)
		want int
	}{{KeyRevocationQuick, 2}, {KeyRevocation, LookupFullWindow}} {
		w := &windowed{fake: fk, copies: []string{fk.token, fk.token}}
		if _, err := c.read(context.Background(), RevokeParams{Keys: ks, Resolver: w, Servers: 2}, u); err != nil || len(w.asked) != 1 || w.asked[0] != c.want {
			t.Errorf("asked %v, want %d (%v)", w.asked, c.want, err)
		}
	}
}

// lookupCounter counts the account lookups and the applied-record requests.
type lookupCounter struct {
	*fake
	stored, applied int
}

func (c *lookupCounter) LookupAll(ctx context.Context, acct string, expect int) ([]string, error) {
	c.stored++
	return c.fake.LookupAll(ctx, acct, expect)
}

func (c *lookupCounter) AppliedAll(ctx context.Context, acct string) (map[string]Applied, error) {
	c.applied++
	return c.fake.AppliedAll(ctx, acct)
}

// KeyRevocations answers for each key what KeyRevocation does, from one read.
func TestKeyRevocationsIsKeyRevocationFromOneRead(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	_, apub, _ := ks.Account()
	both, one, later, missing := userKey(t), userKey(t), userKey(t), userKey(t)
	at := func(entries map[string]int64) string {
		ac := jwt.NewAccountClaims(apub)
		ac.Revocations = jwt.RevocationList{}
		for k, unix := range entries {
			ac.Revocations.Revoke(k, time.Unix(unix, 0))
		}
		tok, err := ac.Encode(op)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
	pubs := []string{both, one, later, missing}
	for name, c := range map[string]struct {
		stored  []string
		applied map[string]Applied
	}{
		"differing copies":   {stored: []string{at(map[string]int64{both: 100, one: 200, later: 300}), at(map[string]int64{both: 150, later: 900})}},
		"account-wide entry": {stored: []string{at(map[string]int64{jwt.All: 500, both: 100, later: 900}), at(map[string]int64{both: 700})}},
		"applied differs": {stored: []string{at(map[string]int64{both: 100}), at(map[string]int64{both: 100})},
			applied: map[string]Applied{"s1": {JWT: at(map[string]int64{later: 400})}, "s2": {NotLoaded: true}}},
	} {
		fk.all, fk.applied = c.stored, c.applied
		r := &lookupCounter{fake: fk}
		p := RevokeParams{Keys: ks, Resolver: r, Servers: 2}
		got, err := KeyRevocations(context.Background(), p, pubs)
		if err != nil || len(got) != len(pubs) || r.stored != 1 || r.applied != 1 {
			t.Fatalf("%s: %+v %v, %d lookups, %d applied", name, got, err, r.stored, r.applied)
		}
		for _, k := range pubs {
			if want, err := KeyRevocation(context.Background(), p, k); err != nil || got[k] != want {
				t.Errorf("%s: %+v, want %+v (%v)", name, got[k], want, err)
			}
		}
	}
	// a silent server is named, and nothing is answered
	fk.all, fk.applied = []string{fk.token}, map[string]Applied{"s1": {NotLoaded: true}}
	p := RevokeParams{Keys: ks, Resolver: fk, Servers: 2}
	got, err := KeyRevocations(context.Background(), p, pubs)
	_, want := KeyRevocation(context.Background(), p, both)
	if got != nil || err == nil || want == nil || err.Error() != want.Error() || !strings.Contains(err.Error(), "server s2 did not answer") {
		t.Fatalf("silent: %+v %v, want %v", got, err, want)
	}
}

// Only a key that every copy revokes, stored and applied, is there, with the earliest time.
func TestRevocationsInEveryCopy(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	_, apub, _ := ks.Account()
	u, other := userKey(t), userKey(t)
	at := func(entries map[string]int64) string {
		ac := jwt.NewAccountClaims(apub)
		ac.Revocations = jwt.RevocationList{}
		for k, unix := range entries {
			ac.Revocations.Revoke(k, time.Unix(unix, 0))
		}
		tok, err := ac.Encode(op)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	none, early, late := at(nil), at(map[string]int64{u: 100}), at(map[string]int64{u: 200, other: 200})
	applied := func(s1, s2 string) map[string]Applied {
		return map[string]Applied{"s1": {Name: "s1", JWT: s1}, "s2": {Name: "s2", JWT: s2}}
	}
	fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
	p := RevokeParams{Keys: ks, Resolver: fk, Servers: 2}
	for name, c := range map[string]struct {
		stored  []string
		applied map[string]Applied
		want    map[string]int64
	}{
		"in all":                      {[]string{late, late}, applied(late, late), map[string]int64{u: 200, other: 200}},
		"in one stored copy":          {[]string{none, late}, nil, nil},
		"in the stored copies only":   {[]string{late, late}, applied(late, none), nil},
		"in the applied copies only":  {[]string{none, none}, applied(late, late), nil},
		"different times":             {[]string{late, early}, nil, map[string]int64{u: 100}},
		"an earlier time is applied":  {[]string{late, late}, applied(late, early), map[string]int64{u: 100}},
		"all keys, and one by itself": {[]string{at(map[string]int64{jwt.All: 150}), late}, nil, map[string]int64{u: 150, other: 150}},
		"all keys in every copy":      {[]string{at(map[string]int64{jwt.All: 150}), at(map[string]int64{jwt.All: 300, u: 50})}, nil, map[string]int64{jwt.All: 150, u: 150}},
	} {
		fk.all, fk.applied = c.stored, c.applied
		got, err := RevocationsInEveryCopy(context.Background(), p)
		if err != nil || len(got) != len(c.want) {
			t.Errorf("%s: %v %v, want %v", name, got, err, c.want)
		}
		for k, unix := range c.want {
			if got[k].Unix() != unix {
				t.Errorf("%s: %.8s at %v, want %d", name, k, got[k], unix)
			}
		}
	}
	// a server that does not answer for its stored or its applied copy
	for name, c := range map[string]struct {
		stored  []string
		applied map[string]Applied
	}{
		"stored":  {[]string{late}, applied(late, late)},
		"applied": {[]string{late, late}, map[string]Applied{"s1": {Name: "s1", JWT: late}}},
	} {
		fk.all, fk.applied = c.stored, c.applied
		if got, err := RevocationsInEveryCopy(context.Background(), p); err == nil || got != nil {
			t.Errorf("a silent server, %s: %v %v", name, got, err)
		}
	}
}
