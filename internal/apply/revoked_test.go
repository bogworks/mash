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

func TestKeyRevokedCoversEveryServer(t *testing.T) {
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
		if got, err := KeyRevoked(context.Background(), p, u); err != nil || !got {
			t.Fatalf("mixed copies %d: %v %v", len(all), got, err)
		}
	}
	// every copy clean
	fk.all = []string{clean, clean}
	if got, err := KeyRevoked(context.Background(), p, u); err != nil || got {
		t.Fatalf("clean: %v %v", got, err)
	}
	// a silent server: refuse, even though the one that answered is clean
	fk.all = []string{clean}
	if got, err := KeyRevoked(context.Background(), p, u); err == nil || got || !strings.Contains(err.Error(), "only 1 of 2") {
		t.Fatalf("silent: %v %v", got, err)
	}
	// a server with no JWT
	fk.all = []string{clean, ""}
	if _, err := KeyRevoked(context.Background(), p, u); err == nil {
		t.Fatal("a server holding no JWT was read as clean")
	}
	// an unverifiable copy (another account's)
	other := userKey(t)
	bad, _ := jwt.NewAccountClaims(other).Encode(op)
	fk.all = []string{clean, bad}
	if _, err := KeyRevoked(context.Background(), p, u); err == nil {
		t.Fatal("an unverifiable copy was skipped")
	}
	// an incomplete set: --servers says 3 but two replied
	fk.all = []string{clean, clean}
	p3 := p
	p3.Servers = 3
	if _, err := KeyRevoked(context.Background(), p3, u); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("incomplete set: %v", err)
	}
	// a refused server set
	fk.serversErr = fmt.Errorf("%w: too many", ErrServerSetRefused)
	if _, err := KeyRevoked(context.Background(), p, u); !errors.Is(err, ErrServerSetRefused) {
		t.Fatalf("refused set: %v", err)
	}
	if fk.pushes != 0 {
		t.Fatal("KeyRevoked pushed")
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
	// KeyRevoked, a released read, does not ask for the applied records
	fk.all, fk.applied = []string{clean, clean}, map[string]Applied{"ID1": loaded(later)}
	if got, err := KeyRevoked(context.Background(), p, u); err != nil || got {
		t.Fatalf("KeyRevoked: %v %v", got, err)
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
		// KeyRevoked keeps its count text
		if _, err := KeyRevoked(context.Background(), p, u); err == nil || !strings.Contains(err.Error(), "only 1 of 2") || strings.Contains(err.Error(), "server s2") {
			t.Errorf("%s: KeyRevoked: %v", c.name, err)
		}
	}
}
