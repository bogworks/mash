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
