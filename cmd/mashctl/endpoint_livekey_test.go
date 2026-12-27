package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/mint"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// fakeKeyRevokedAt makes the account revoke pub at the time at, and no other key.
func fakeKeyRevokedAt(t *testing.T, pub string, at time.Time) {
	t.Helper()
	prev := keyRevokedAt
	keyRevokedAt = func(_ context.Context, _ config.Config, _ func(string) string, _ int, p string, read revRead) (apply.KeyRevocationTimes, error) {
		if read != revReadFull {
			t.Errorf("the key's revocation was read quickly")
		}
		if p != pub {
			return apply.KeyRevocationTimes{}, nil
		}
		return revokedEverywhereAt(at)
	}
	t.Cleanup(func() { keyRevokedAt = prev })
}

func (h *fleetEnv) issuedKV() jetstream.KeyValue {
	h.t.Helper()
	js, err := jetstream.New(h.e.Conn(h.t, h.e.AdminCreds))
	if err != nil {
		h.t.Fatal(err)
	}
	kv, err := testenv.Signed(context.Background(), js, store.IssuedBucket)
	if err != nil {
		h.t.Fatal(err)
	}
	return kv
}

// putIssued writes the issue record entry of pub as it is given, with none of the checks of a real write.
func (h *fleetEnv) putIssued(pub string, value []byte) {
	h.t.Helper()
	if _, err := h.issuedKV().Put(context.Background(), pub, value); err != nil {
		h.t.Fatal(err)
	}
}

func damagedEntry(a sap.Address, pub string) []byte {
	b, _ := json.Marshal(store.Issued{PublicKey: pub, Address: a.Flat(), Owner: a.Owner, Kind: store.IssuedEndpoint,
		Tags: []string{}, Purpose: store.PurposeIssue, IssuedAt: "not a time"})
	return b
}

// pubFile writes pub to a file for --public-key.
func pubFile(t *testing.T, pub string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "cur.pub")
	if err := os.WriteFile(p, []byte(pub+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func flat(s string) string { return strings.Join(strings.Fields(s), " ") }

// seedNoRecord is seed without the issue record entry that seed writes: the directory record and the creds file.
func (h *fleetEnv) seedNoRecord(a sap.Address) (pub string) {
	h.t.Helper()
	m, err := mint.Mint(h.keys(), a, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.creds(a), m.Creds, 0o600); err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.adminOf().Provision(context.Background(), a, m.UserPub, m.AccountPub, "", admin.Meta{}); err != nil {
		h.t.Fatal(err)
	}
	return m.UserPub
}

// recordTaggedAt records pub for a as issued at at, by the writer that tags its entries tag.
func (h *fleetEnv) recordTaggedAt(a sap.Address, pub, tag string, at time.Time) {
	h.t.Helper()
	rec := store.Issued{PublicKey: pub, Address: a.Flat(), Owner: a.Owner, Kind: store.IssuedEndpoint, Tags: []string{tag},
		Purpose: store.PurposeIssue, IssuedAt: at.UTC().Format(time.RFC3339)}
	if err := h.adminOf().RecordIssuedChecked(context.Background(), rec); err != nil {
		h.t.Fatal(err)
	}
}

// liveKey is an endpoint whose key has a renewal at at recorded, with its public key file.
func liveKey(t *testing.T, h *fleetEnv, name string, at time.Time) (a sap.Address, pub, file string) {
	t.Helper()
	a = ad(name)
	pub = h.seedNoRecord(a)
	h.recordTaggedAt(a, pub, renewTag, at)
	return a, pub, pubFile(t, pub)
}

// followNewKey follows the hint "mash key create --out NAME.seed" as printed, and reissues the endpoint, which exists,
// with the key it made.
func followNewKey(t *testing.T, h *fleetEnv, a sap.Address) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	if _, se, code := followHint(t, h, "mash key create --out NAME.seed"); code != 0 {
		t.Fatalf("the hint: %d %q", code, se)
	}
	file := filepath.Join(dir, "NAME.seed.pub")
	pub := strings.TrimSpace(string(mustRead(t, file)))
	out := filepath.Join(t.TempDir(), "new.join")
	if so, se, code := h.run("endpoint", "reissue", a.String(), "--out", out, "--public-key", file); code != 0 || userOf(t, h, a) != pub {
		t.Errorf("after the hint: %d %q %q", code, so, se)
	}
}

// reissue --public-key of the live key: a revocation one second before the newest issue time cancels an older
// credential only, so the check passes and the refusal is that nothing would be rotated. At that time or later the key
// is revoked.
func TestEndpointReissueRevokedLiveKeyBoundary(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	a, pub, file := liveKey(t, h, "lk1", at)
	out := filepath.Join(t.TempDir(), "x.join")
	for _, c := range []struct {
		rev  time.Time
		want string
	}{
		{at.Add(-time.Second), "already this endpoint's key"},
		{at, "was revoked"},
		{at.Add(time.Second), "was revoked"},
	} {
		fakeKeyRevokedAt(t, pub, c.rev)
		for _, extra := range [][]string{nil, {"--dry-run"}} {
			so, se, code := h.run(append([]string{"endpoint", "reissue", a.String(), "--out", out, "--public-key", file}, extra...)...)
			if code != 1 || so != "" || !strings.Contains(flat(se), c.want) {
				t.Errorf("%v %v: %d %q %q", c.rev.Sub(at), extra, code, so, se)
			}
		}
	}
}

// The other places with a live renewed key: create --public-key, the staged key of create and of reissue, and the
// resume of a reissue --public-key.
func TestEndpointLiveRevokedKeyIsNotRefused(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	at := time.Now().Add(-time.Minute).Truncate(time.Second)

	t.Run("create with a supplied key", func(t *testing.T) {
		a, pub, file := liveKey(t, h, "lk2", at)
		fakeKeyRevokedAt(t, pub, at.Add(-time.Second))
		out := filepath.Join(t.TempDir(), "x.join")
		if so, se, code := h.run("endpoint", "create", a.String(), "--out", out, "--public-key", file); code != 0 {
			t.Fatalf("%d %q %q", code, so, se)
		}
	})
	for _, verb := range []string{"create", "reissue"} {
		t.Run(verb+" with a staged key", func(t *testing.T) {
			a, pub, _ := liveKey(t, h, "lk-"+verb, at)
			fakeKeyRevokedAt(t, pub, at.Add(-time.Second))
			pending := h.creds(a) + ".pending"
			if err := os.WriteFile(pending, credsSeed(t, h.creds(a)), 0o600); err != nil {
				t.Fatal(err)
			}
			if so, se, code := h.run("endpoint", verb, a.String()); code != 0 || !gone(t, pending) {
				t.Fatalf("%d %q %q", code, so, se)
			}
			if got := userOf(t, h, a); got != pub {
				t.Error("the key changed")
			}
		})
	}
	t.Run("resume", func(t *testing.T) {
		a, _, _ := liveKey(t, h, "lk3", at)
		out := t.TempDir()
		pub1, file1, _ := epKey(t, out, "k1")
		jf := filepath.Join(out, "new.join")
		args := []string{"endpoint", "reissue", a.String(), "--out", jf, "--public-key", file1}
		if code := killAt(h, &epAfterEnroll, args...); code != -1 {
			t.Fatalf("not stopped: %d", code)
		}
		rec, found, err := h.adminOf().IssuedByKey(context.Background(), pub1)
		if err != nil || !found {
			t.Fatalf("record: %v %v", found, err)
		}
		iat, err := time.Parse(time.RFC3339, rec.IssuedAt)
		if err != nil {
			t.Fatal(err)
		}
		h.recordTaggedAt(ad("lk3"), pub1, renewTag, iat) // as renew records it
		fakeKeyRevokedAt(t, pub1, iat.Add(-time.Second))
		if so, se, code := h.run(args...); code != 0 || !gone(t, jf+".pending") || gone(t, jf) {
			t.Fatalf("%d %q %q", code, so, se)
		}
	})
}

// A revoked key stays refused when it is not the key the directory names, whatever its record's time; when its record
// is marked revoked; and when its record is for another address.
func TestEndpointRevokedKeyStaysRefused(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	out := filepath.Join(t.TempDir(), "x.join")
	refused := func(t *testing.T, a sap.Address, pub, file string) {
		t.Helper()
		fakeKeyRevokedAt(t, pub, at.Add(-time.Hour))
		before := epSnapshot(t, h, h.dir)
		for _, verb := range []string{"create", "reissue"} {
			so, se, code := h.run("endpoint", verb, a.String(), "--out", out, "--public-key", file)
			if code != 1 || so != "" || !strings.Contains(flat(se), "was revoked hint: mash key create --out NAME.seed") {
				t.Errorf("%s: %d %q %q", verb, code, so, se)
			}
		}
		if got := epSnapshot(t, h, h.dir); got != before {
			t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
		}
		followNewKey(t, h, a)
	}
	t.Run("not the current key", func(t *testing.T) {
		a, _, _ := liveKey(t, h, "nc", at)
		other, file, _ := epKey(t, t.TempDir(), "o")
		h.recordAt(a, other, time.Now())
		refused(t, a, other, file)
	})
	t.Run("record marked revoked", func(t *testing.T) {
		a, pub, file := liveKey(t, h, "mk", at)
		if err := h.adminOf().MarkRevoked(context.Background(), pub, at.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		refused(t, a, pub, file)
	})
	t.Run("record for another address", func(t *testing.T) {
		a := ad("oa")
		pub := h.seedNoRecord(a)
		h.recordAt(ad("elsewhere"), pub, at)
		refused(t, a, pub, pubFile(t, pub))
	})
}

// A full history that is covered gives the newest issue time, also when the entry issued then is no longer kept and only
// max_issued_at holds it. For the directory's key a revocation at that time or later is refused. One before it is live
// while the renewal's entry is kept; once that is dropped mashctl cannot tell, and a plain reissue gives a new key.
func TestEndpointRevokedKeyWithFullCoveredHistory(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	var a sap.Address
	var pub, file string
	fill := func(name string) { // a full history, with the renewal's entry the oldest one kept
		t.Helper()
		a, pub, file = liveKey(t, h, name, at)
		h.fillHistory(a, pub)
		for range 2 {
			h.recordAt(a, pub, at.Add(-10*time.Second))
		}
	}
	full := func(renewed time.Time) {
		t.Helper()
		if times, _, err := h.adminOf().IssuedHistoryByKey(context.Background(), pub); err != nil || !times.Truncated || !times.Covered ||
			!times.Max.Equal(at) || !times.Latest.Before(at) || !times.Renewed.Equal(renewed) {
			t.Fatalf("not full and covered, with the newest time %v and renewal %v: %+v %v", at, renewed, times, err)
		}
	}
	fill("fc")
	full(at)
	env := func(k string) string { return h.env[k] }
	cfg, err := loadCtlConfig(env, config.LookupFromFunc(env), true)
	if err != nil {
		t.Fatal(err)
	}
	check := func(rev time.Time, want bool, wantUnsure epUnsure) {
		t.Helper()
		fakeKeyRevokedAt(t, pub, rev)
		if revoked, _, unsure, err := epRevokedFor(context.Background(), h.adminOf(), cfg, env, 0, a, pub); err != nil || revoked != want || unsure != wantUnsure {
			t.Errorf("%v: %v %v %v", rev.Sub(at), revoked, unsure, err)
		}
	}
	out := filepath.Join(t.TempDir(), "x.join")
	revoked := func() {
		t.Helper()
		for _, rev := range []time.Time{at, at.Add(time.Second)} {
			check(rev, true, epSure)
			before := epSnapshot(t, h, h.dir, filepath.Dir(out))
			for _, verb := range []string{"create", "reissue"} {
				so, se, code := h.run("endpoint", verb, a.String(), "--out", out, "--public-key", file)
				if code != 1 || so != "" || !strings.Contains(flat(se), "was revoked hint: mash key create --out NAME.seed") {
					t.Errorf("%v %s: %d %q %q", rev.Sub(at), verb, code, so, se)
				}
			}
			if got := epSnapshot(t, h, h.dir, filepath.Dir(out)); got != before {
				t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
			}
		}
	}
	// the revoked cases first: the live create changes state
	revoked()
	check(at.Add(-time.Second), false, epSure)
	so, se, code := h.run("endpoint", "reissue", a.String(), "--out", out, "--public-key", file)
	if code != 1 || so != "" || !strings.Contains(flat(se), "already this endpoint's key") {
		t.Errorf("reissue: %d %q %q", code, so, se)
	}
	if so, se, code := h.run("endpoint", "create", a.String(), "--out", out, "--public-key", file); code != 0 {
		t.Errorf("create: %d %q %q", code, so, se)
	}

	// another endpoint: one more record drops the renewal's entry
	fill("fd")
	h.recordAt(a, pub, at.Add(-10*time.Second))
	full(time.Time{})
	out = filepath.Join(t.TempDir(), "y.join")
	revoked()
	check(at.Add(-time.Second), false, epNoRenewal)
	before := epSnapshot(t, h, h.dir, filepath.Dir(out))
	want := fmt.Sprintf("the account has a revocation for the public key %.8s..., and its issue record is full and no longer holds an entry of a renewal, so mashctl cannot tell whether the key is still good; nothing was changed", pub)
	hint := "mashctl endpoint reissue " + a.String()
	for _, verb := range []string{"create", "reissue"} {
		so, se, code := h.run("endpoint", verb, a.String(), "--out", out, "--public-key", file)
		if code != 1 || so != "" || !strings.Contains(flat(se), want) || !hinted(se, hint) {
			t.Errorf("%s: %d %q %q", verb, code, so, se)
		}
	}
	if got := epSnapshot(t, h, h.dir, filepath.Dir(out)); got != before {
		t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
	}
	if so, se, code := h.run("endpoint", "reissue", a.String()); code != 0 || userOf(t, h, a) == pub {
		t.Errorf("the advice does not work: %d %q %q", code, so, se)
	}
}

// An endpoint whose record was written in a later second than its JWT was signed: a revocation dated at the iat cancels
// that JWT, so the key is revoked. It is revoked one second before it too: no renewal recorded the key.
func TestEndpointRevokedKeyAtTheIatOfASlowEnrollment(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a := ad("iat")
	pub, file, _ := epKey(t, t.TempDir(), "iat")
	res, err := enroll.Create(context.Background(), enroll.Deps{Keys: h.keys(), Admin: h.adminOf(), Account: h.accountPub(),
		Generation: func(context.Context) (int, error) { // called after signing, before recording
			for start := time.Now().Unix(); time.Now().Unix() <= start; {
				time.Sleep(10 * time.Millisecond)
			}
			return 0, nil
		}}, enroll.Request{Addr: a, PublicKey: pub})
	if err != nil {
		t.Fatal(err)
	}
	uc, err := jwt.DecodeUserClaims(res.JWT)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(uc.IssuedAt, 0)
	env := func(k string) string { return h.env[k] }
	cfg, err := loadCtlConfig(env, config.LookupFromFunc(env), true)
	if err != nil {
		t.Fatal(err)
	}
	check := func(rev time.Time, want bool) {
		t.Helper()
		fakeKeyRevokedAt(t, pub, rev)
		if revoked, _, unsure, err := epRevokedFor(context.Background(), h.adminOf(), cfg, env, 0, a, pub); err != nil || revoked != want || unsure != epSure {
			t.Errorf("%v: %v %v %v", rev.Sub(at), revoked, unsure, err)
		}
	}
	out := filepath.Join(t.TempDir(), "x.join")
	check(at, true)
	before := epSnapshot(t, h, h.dir, filepath.Dir(out))
	for _, verb := range []string{"reissue", "create"} {
		so, se, code := h.run("endpoint", verb, a.String(), "--out", out, "--public-key", file)
		if code != 1 || so != "" || !strings.Contains(flat(se), "was revoked hint: mash key create --out NAME.seed") {
			t.Errorf("%s: %d %q %q", verb, code, so, se)
		}
	}
	if got := epSnapshot(t, h, h.dir, filepath.Dir(out)); got != before {
		t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
	}
	check(at.Add(-time.Second), true)
	followNewKey(t, h, a)
}

// An untagged record later than its credential, as mashctl v0.6.5 and earlier could write it, does not show that a key
// is live: a revocation dated between the two covers the credential.
func TestEndpointRevokedKeyOfAnUntaggedLaterRecord(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	out := filepath.Join(t.TempDir(), "x.join")
	for _, verb := range []string{"create", "reissue"} {
		for _, staged := range []bool{false, true} {
			name := "late-" + verb
			if staged {
				name += "-staged"
			}
			t.Run(name, func(t *testing.T) {
				a := ad(name)
				pub := h.seedNoRecord(a)
				raw, err := os.ReadFile(h.creds(a))
				if err != nil {
					t.Fatal(err)
				}
				tok, err := jwt.ParseDecoratedJWT(raw)
				if err != nil {
					t.Fatal(err)
				}
				uc, err := jwt.DecodeUserClaims(tok)
				if err != nil {
					t.Fatal(err)
				}
				iat := time.Unix(uc.IssuedAt, 0)
				h.recordAt(a, pub, iat.Add(2*time.Second))
				fakeKeyRevokedAt(t, pub, iat.Add(time.Second))
				args := []string{"endpoint", verb, a.String()}
				want, hint := "was revoked", "mash key create --out NAME.seed"
				extras := [][]string{nil, {"--dry-run"}}
				if staged {
					pending := h.creds(a) + ".pending"
					if err := os.WriteFile(pending, credsSeed(t, h.creds(a)), 0o600); err != nil {
						t.Fatal(err)
					}
					want = "the staged key was revoked; it was kept: move it aside and run again: " + pending
					// the endpoint exists, so a new key comes from a reissue, also after a create
					hint = "mv -n " + pending + " " + pending + ".old && mashctl endpoint reissue " + a.String()
					extras = [][]string{nil}
				} else {
					args = append(args, "--out", out, "--public-key", pubFile(t, pub))
				}
				before := epSnapshot(t, h, h.dir, filepath.Dir(out))
				// a long path is printed whole, so compare with all space taken out
				squeeze := func(s string) string { return strings.Join(strings.Fields(s), "") }
				for _, extra := range extras {
					so, se, code := h.run(append(args, extra...)...)
					if code != 1 || so != "" || !strings.Contains(squeeze(se), squeeze(want)) || !hinted(se, hint) {
						t.Errorf("%v: %d %q %q", extra, code, so, se)
					}
				}
				if got := epSnapshot(t, h, h.dir, filepath.Dir(out)); got != before {
					t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
				}
				time.Sleep(time.Until(iat.Add(3 * time.Second))) // the record planted above is dated after the credential
				if !staged {
					followNewKey(t, h, a)
					return
				}
				if so, se, code := followHint(t, h, hint); code != 0 || !gone(t, h.creds(a)+".pending") || userOf(t, h, a) == pub {
					t.Errorf("after the hint: %d %q %q", code, so, se)
				}
			})
		}
	}
}

// Only a renewal's entry, from renew or from scripts/policymigrate, shows that a revoked key is live. A later untagged
// entry of the key does not move the time a revocation is compared with.
func TestEndpointRevokedKeyComparedWithTheRenewal(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	env := func(k string) string { return h.env[k] }
	cfg, err := loadCtlConfig(env, config.LookupFromFunc(env), true)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	for _, tag := range []string{renewTag, store.IssuedTagResigned} {
		t.Run(tag, func(t *testing.T) {
			a := ad("cmp-" + tag)
			pub := h.seedNoRecord(a)
			h.recordTaggedAt(a, pub, tag, at)
			h.recordAt(a, pub, at.Add(10*time.Second))
			for _, c := range []struct {
				rev  time.Duration
				want bool
			}{{-time.Second, false}, {0, true}, {5 * time.Second, true}, {10 * time.Second, true}} {
				fakeKeyRevokedAt(t, pub, at.Add(c.rev))
				if revoked, _, unsure, err := epRevokedFor(context.Background(), h.adminOf(), cfg, env, 0, a, pub); err != nil || revoked != c.want || unsure != epSure {
					t.Errorf("%v: %v %v %v", c.rev, revoked, unsure, err)
				}
			}
		})
	}
}

// recordKinds are the ways an issue record gives no issue time to compare with, each with the text of the refusal.
// spoil makes the record of the key so. incomplete comes last: it takes the history marker off the whole bucket.
func recordKinds(t *testing.T, h *fleetEnv, at time.Time) []recordKind {
	t.Helper()
	const (
		noRecord  = "and the key has no issue record, so mashctl cannot tell whether the key is still good; nothing was changed"
		noRenewal = "and its issue record is full and no longer holds an entry of a renewal, so mashctl cannot tell whether the key is still good; nothing was changed"
		damaged   = "and its issue record is damaged or incomplete, so mashctl cannot tell whether the key is still good; endpoint reissue and endpoint delete refuse this key too, so revoke it by hand in the account JWT; nothing was changed"
	)
	// older adds enough earlier entries that an unmarked bucket cannot show the history complete
	older := func(a sap.Address, pub string) {
		for i := range store.IssuedMinHistory {
			h.recordAt(a, pub, at.Add(time.Duration(i-store.IssuedMinHistory)*time.Second))
		}
	}
	return []recordKind{
		{"missing", noRecord, "", func(sap.Address, string) {}},
		{"malformed", damaged, "missing or malformed issued_at", func(a sap.Address, pub string) { h.putIssued(pub, damagedEntry(a, pub)) }},
		{"truncated", damaged, "re-recorded 64 times or more", func(a sap.Address, pub string) {
			for i := range store.IssuedHistory { // written as an older mashctl did: no max_issued_at
				b, err := json.Marshal(store.Issued{PublicKey: pub, Address: a.Flat(), Owner: a.Owner, Kind: store.IssuedEndpoint,
					Tags: []string{}, Purpose: store.PurposeIssue, IssuedAt: at.Add(time.Duration(i+1-store.IssuedHistory) * time.Second).UTC().Format(time.RFC3339)})
				if err != nil {
					t.Fatal(err)
				}
				h.putIssued(pub, b)
			}
			if times, _, err := h.adminOf().IssuedHistoryByKey(context.Background(), pub); err != nil || !times.Truncated || times.Covered {
				t.Fatalf("not truncated and uncovered: %+v %v", times, err)
			}
		}},
		{"norenewal", noRenewal, "", func(a sap.Address, pub string) {
			for i := range store.IssuedHistory {
				h.recordAt(a, pub, at.Add(time.Duration(i+1-store.IssuedHistory)*time.Second))
			}
			if times, _, err := h.adminOf().IssuedHistoryByKey(context.Background(), pub); err != nil || !times.Truncated || !times.Covered || !times.Renewed.IsZero() {
				t.Fatalf("not full and covered with no renewal: %+v %v", times, err)
			}
		}},
		{"incomplete", damaged, "cannot be shown to be complete", func(a sap.Address, pub string) {
			older(a, pub)
			h.unmarkIssuedStream()
			var inc *admin.IncompleteHistoryError
			if _, _, err := h.adminOf().IssuedHistoryByKey(context.Background(), pub); !errors.As(err, &inc) {
				t.Fatalf("not incomplete: %v", err)
			}
		}},
	}
}

type recordKind struct {
	name, text string
	why        string // what reissue and delete give as their reason to refuse
	spoil      func(a sap.Address, pub string)
}

// plain reports whether the refusal for this kind hints a plain reissue.
func (k recordKind) plain() bool { return k.name == "missing" || k.name == "norenewal" }

// hinted reports whether the output se ends with the hint, or has no hint at all when hint is "".
func hinted(se, hint string) bool {
	if hint == "" {
		return !strings.Contains(se, "hint:")
	}
	return strings.HasSuffix(se, "\nhint: "+hint+"\n")
}

// With no trustworthy issue time the current key is neither live nor known revoked. With no record, or a full one with
// no renewal's entry, the refusal hints a plain reissue, which works. With a damaged or incomplete one there is no hint,
// and reissue and delete refuse too.
func TestEndpointRevokedKeyWithDamagedRecord(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	for _, k := range recordKinds(t, h, at) {
		t.Run(k.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "x.join")
			a := ad("d-" + k.name)
			pub := h.seedNoRecord(a)
			k.spoil(a, pub)
			file := pubFile(t, pub)
			fakeKeyRevokedAt(t, pub, at.Add(-time.Hour))
			before := epSnapshot(t, h, h.dir)
			hint := ""
			if k.plain() {
				hint = "mashctl endpoint reissue " + a.String()
			}
			want := fmt.Sprintf("the account has a revocation for the public key %.8s..., %s", pub, k.text)
			for _, verb := range []string{"create", "reissue"} {
				so, se, code := h.run("endpoint", verb, a.String(), "--out", out, "--public-key", file)
				if code != 1 || so != "" || !strings.Contains(flat(se), want) || !hinted(se, hint) {
					t.Errorf("%s: %d %q %q", verb, code, so, se)
				}
			}
			if !k.plain() { // what the text says of the other two commands
				for _, args := range [][]string{{"reissue", a.String()}, {"delete", a.String(), "--yes"}} {
					n := len(*calls)
					so, se, code := h.run(append([]string{"endpoint"}, args...)...)
					if code != 1 || so != "" || !strings.Contains(flat(se), k.why) || len(*calls) != n {
						t.Errorf("%v: %d %q %q, %d revocations", args, code, so, se, len(*calls)-n)
					}
				}
			}
			if got := epSnapshot(t, h, h.dir); got != before {
				t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
			}
			if !k.plain() { // the marker of this rotation gets no hint either: another key would be refused too
				mustWrite(t, out+".pending", epMarker(pub, a, false))
				for _, verb := range []string{"create", "reissue"} {
					so, se, code := h.run("endpoint", verb, a.String(), "--out", out, "--public-key", file)
					if code != 1 || so != "" || !strings.Contains(flat(se), want) || !hinted(se, "") {
						t.Errorf("%s with a marker: %d %q %q", verb, code, so, se)
					}
				}
			}
			if k.plain() {
				if so, se, code := h.run("endpoint", "reissue", a.String()); code != 0 {
					t.Errorf("the advice does not work: %d %q %q", code, so, se)
				}
			}
		})
	}
}

// The staged places, for each kind of record. Every run reads the .pending file again, so the hint moves it aside and
// reissues, and the test follows it as printed. With a damaged record there is no hint.
func TestEndpointStagedRevokedKeyWithDamagedRecord(t *testing.T) {
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	for i := range len(recordKinds(t, nil, at)) {
		h := newFleetEnv(t) // one server for each kind: one does not hold the inboxes of every case
		calls := fakeRevoke(t, nil)
		k := recordKinds(t, h, at)[i]
		for _, join := range []bool{false, true} {
			for _, verb := range []string{"create", "reissue"} {
				name := k.name + "-" + verb
				if join {
					name += "-join"
				}
				t.Run(name, func(t *testing.T) {
					a := ad("sd-" + name)
					pub := h.seedNoRecord(a)
					k.spoil(a, pub)
					fakeKeyRevokedAt(t, pub, at.Add(-time.Hour))
					pending := h.creds(a) + ".pending"
					args := []string{"endpoint", verb, a.String()}
					if join {
						jf := filepath.Join(t.TempDir(), "x.join")
						pending = jf + ".pending"
						args = append(args, "--out", jf)
					}
					if err := os.WriteFile(pending, credsSeed(t, h.creds(a)), 0o600); err != nil {
						t.Fatal(err)
					}
					hint := ""
					if k.plain() {
						hint = "mv -n " + pending + " " + pending + ".old && mashctl endpoint reissue " + a.String()
						if join {
							hint += " --out " + strings.TrimSuffix(pending, ".pending")
						}
					}
					want := "the account has a revocation for the staged key " + pending + ", " + k.text
					before := epSnapshot(t, h, h.dir)
					so, se, code := h.run(args...)
					// a long path is printed whole, so compare with all space taken out,
					// and the comma after it is dropped where the line breaks
					squeeze := func(s string) string { return strings.ReplaceAll(strings.Join(strings.Fields(s), ""), ",", "") }
					if code != 1 || so != "" || !strings.Contains(squeeze(se), squeeze(want)) || !hinted(se, hint) {
						t.Fatalf("%d %q %q", code, so, se)
					}
					if got := epSnapshot(t, h, h.dir); got != before {
						t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
					}
					if !k.plain() {
						// the other two commands, with the pending file in place and then out of the way
						refuse := func() {
							for _, args := range [][]string{{"reissue", a.String()}, {"delete", a.String(), "--yes"}} {
								n := len(*calls)
								so, se, code := h.run(append([]string{"endpoint"}, args...)...)
								if code != 1 || so != "" || len(*calls) != n {
									t.Errorf("%v: %d %q %q, %d revocations", args, code, so, se, len(*calls)-n)
								}
							}
						}
						refuse()
						if err := os.Rename(pending, filepath.Join(t.TempDir(), "kept")); err != nil {
							t.Fatal(err)
						}
						refuse()
						return
					}
					if so, se, code := followHint(t, h, hint); code != 0 || !gone(t, pending) {
						t.Fatalf("after the hint: %d %q %q", code, so, se)
					}
				})
			}
		}
	}
}

// A read that fails is neither "live" nor "revoked".
func TestEndpointRevokedKeyReadFailures(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	a, pub, file := liveKey(t, h, "rf", at)
	fakeKeyRevokedAt(t, pub, at.Add(-time.Second))
	cfg, err := loadCtlConfig(func(k string) string { return h.env[k] }, config.LookupFromFunc(func(k string) string { return h.env[k] }), true)
	if err != nil {
		t.Fatal(err)
	}
	env := func(k string) string { return h.env[k] }

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if revoked, _, unsure, err := epRevokedFor(cancelled, h.adminOf(), cfg, env, 0, a, pub); err == nil || revoked || unsure != epSure {
		t.Errorf("directory read: %v %v %v", revoked, unsure, err)
	}

	out := filepath.Join(t.TempDir(), "x.join")
	unknown := func(t *testing.T) {
		t.Helper()
		for _, verb := range []string{"create", "reissue"} {
			so, se, code := h.run("endpoint", verb, a.String(), "--out", out, "--public-key", file)
			if code != 1 || so != "" || !strings.Contains(flat(se), "cannot tell whether the public key") {
				t.Errorf("%s: %d %q %q", verb, code, so, se)
			}
		}
	}
	t.Run("servers", func(t *testing.T) {
		prev := keyRevokedAt
		t.Cleanup(func() { keyRevokedAt = prev })
		keyRevokedAt = func(context.Context, config.Config, func(string) string, int, string, revRead) (apply.KeyRevocationTimes, error) {
			return apply.KeyRevocationTimes{}, errors.New("no answer")
		}
		unknown(t)
		pending := h.creds(a) + ".pending"
		if err := os.WriteFile(pending, credsSeed(t, h.creds(a)), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, verb := range []string{"create", "reissue"} {
			so, se, code := h.run("endpoint", verb, a.String())
			if code != 1 || !strings.Contains(flat(se), "cannot tell whether the staged key") {
				t.Errorf("staged %s: %d %q %q", verb, code, so, se)
			}
		}
		if err := os.Rename(pending, filepath.Join(t.TempDir(), "kept")); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("record", func(t *testing.T) {
		h.putIssued(pub, []byte("not json"))
		unknown(t)
	})
}

// renewedWorld is a real server with the endpoint acme.demo.bob created and renewed: the account revokes the key the
// endpoint is using, at one second before the new credential. mailed is the user JWT that renew sent.
type renewedWorld struct {
	w      *confWorld
	cfg    config.Config
	env    func(string) string
	addr   sap.Address
	pub    string
	mailed func() (string, error)
}

func newRenewedWorld(t *testing.T) renewedWorld {
	t.Helper()
	w := newConfWorld(t, true)
	env := func(k string) string { return w.a.env[k] }
	cfg, err := loadCtlConfig(env, config.LookupFromFunc(env), true)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := sap.ParseAddress("acme.demo.bob")
	if err != nil {
		t.Fatal(err)
	}
	prevProbe := renewOpenProbe
	t.Cleanup(func() { renewOpenProbe = prevProbe })
	mailed := func() (string, error) {
		s, err := w.js.Stream(w.ctx, addr.InboxStream())
		if err != nil {
			return "", err
		}
		info, err := s.Info(w.ctx)
		if err != nil {
			return "", err
		}
		m, err := s.GetMsg(w.ctx, info.State.LastSeq)
		if err != nil {
			return "", err
		}
		return string(m.Data), nil
	}
	renewOpenProbe = func(config.Config, func(string) string) (connProbe, func(), error) {
		return func(context.Context) (connScan, error) {
			tok, err := mailed()
			if err != nil {
				return connScan{}, err
			}
			uc, err := jwt.DecodeUserClaims(tok)
			if err != nil {
				return connScan{}, err
			}
			return connScan{Conns: []apply.ConnzServer{{Name: "s1", Conns: []apply.ConnzConn{connOf(uc)}}}}, nil
		}, func() {}, nil
	}

	w.do("endpoint", "create", addr.String())
	w.do("endpoint", "renew", addr.String())
	pub, _, err := w.adm.UserOf(w.ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	if rev, err := keyRevokedAt(w.ctx, cfg, env, serverCount(cfg), pub, revReadFull); err != nil || !rev.Own {
		t.Fatalf("the account has no revocation for the key after renew: %+v %v", rev, err)
	}
	return renewedWorld{w: w, cfg: cfg, env: env, addr: addr, pub: pub, mailed: mailed}
}

// seed is the user seed in the creds file that create wrote.
func (r renewedWorld) seed(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(r.w.a.env["MASH_CONFIG_DIR"], r.addr.String()+".creds"))
	if err != nil {
		t.Fatal(err)
	}
	kp, err := jwt.ParseDecoratedUserNKey(raw)
	if err != nil {
		t.Fatal("no seed in the creds file")
	}
	seed, err := kp.Seed()
	if err != nil {
		t.Fatal("no seed in the creds file")
	}
	return string(seed)
}

// connect signs in to the server with the user JWT tok and the endpoint's seed.
func (r renewedWorld) connect(t *testing.T, tok string, opts ...nats.Option) (*nats.Conn, error) {
	t.Helper()
	return nats.Connect(r.w.url, append([]nats.Option{nats.UserJWTAndSeed(tok, r.seed(t)), nats.NoReconnect(), nats.Timeout(10 * time.Second), nats.ErrorHandler(func(*nats.Conn, *nats.Subscription, error) {})}, opts...)...)
}

// renew for real, on the server. reissue --public-key of the renewed key is not refused as revoked, and the rerun of a
// stopped one finishes with a credential the server takes.
func TestEndpointReissuePublicKeyAfterARealRenew(t *testing.T) {
	// No loneServer here: this renew and this reissue run with the resolver and the waits of the product.
	rw := newRenewedWorld(t)
	w, addr, pub := rw.w, rw.addr, rw.pub
	dir := t.TempDir()
	file, jf := pubFile(t, pub), filepath.Join(dir, "bob.join")
	args := []string{"endpoint", "reissue", addr.String(), "--out", jf, "--public-key", file}
	r := w.run(args...)
	if r.code != 1 || !strings.Contains(flat(r.errs), "already this endpoint's key") || strings.Contains(r.errs, "revoked") {
		t.Fatalf("after renew: %d %q %q", r.code, r.out, r.errs)
	}

	if err := os.WriteFile(jf+".pending", epMarker(pub, addr, false), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := w.run(args...); r.code != 0 {
		t.Fatalf("resume: %d %q %q", r.code, r.out, r.errs)
	}
	b, err := os.ReadFile(jf)
	if err != nil {
		t.Fatal(err)
	}
	var join struct {
		UserJWT string `json:"user_jwt"`
	}
	if err := json.Unmarshal(b, &join); err != nil || join.UserJWT == "" {
		t.Fatalf("join file: %v", err)
	}
	nc, err := rw.connect(t, join.UserJWT)
	if err != nil {
		t.Fatalf("the server refuses the credential of the join file: %v", err)
	}
	nc.Close()
}

// With a damaged issue record no mashctl command replaces or removes a renewed key. The way the refusal names works on
// the server: a revocation put in the account JWT by hand, with no mashctl command, ends the endpoint's credential.
func TestEndpointDamagedRecordKeyIsRevokedByHand(t *testing.T) {
	loneServer(t)
	rw := newRenewedWorld(t)
	w, addr, pub := rw.w, rw.addr, rw.pub
	tok, err := rw.mailed()
	if err != nil {
		t.Fatal(err)
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil || uc.Subject != pub {
		t.Fatalf("the mailed credential is not for the endpoint's key: %v", err)
	}
	closed := make(chan struct{})
	open, err := rw.connect(t, tok, nats.ClosedHandler(func(*nats.Conn) { close(closed) }))
	if err != nil {
		t.Fatalf("the server refuses the renewed credential: %v", err)
	}
	t.Cleanup(open.Close)

	kv, err := w.signed(store.IssuedBucket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(w.ctx, pub, damagedEntry(addr, pub)); err != nil {
		t.Fatal(err)
	}
	e := w.a.src
	before := e.claims().Revocations[pub]
	jf := filepath.Join(t.TempDir(), "bob.join")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"reissue", addr.String(), "--out", jf, "--public-key", pubFile(t, pub)}, "so revoke it by hand in the account JWT; nothing was changed"},
		{[]string{"reissue", addr.String()}, "missing or malformed issued_at"},
		{[]string{"delete", addr.String(), "--yes"}, "missing or malformed issued_at"},
	} {
		r := w.run(append([]string{"endpoint"}, c.args...)...)
		if r.code != 1 || r.out != "" || !strings.Contains(flat(r.errs), c.want) {
			t.Fatalf("%v: %d %q %q", c.args, r.code, r.out, r.errs)
		}
	}
	if got := e.claims().Revocations[pub]; got != before {
		t.Fatalf("a refused command changed the revocation: %d, was %d", got, before)
	}
	nc, err := rw.connect(t, tok)
	if err != nil {
		t.Fatalf("after the refusals the server refuses the credential: %v", err)
	}
	nc.Close()
	if open.IsClosed() {
		t.Fatal("after the refusals the open connection is closed")
	}

	// by hand: the account JWT the server holds, with one more revocation, signed by the operator and pushed
	ac := e.claims()
	now := time.Now()
	if now.Unix() < uc.IssuedAt {
		t.Fatalf("the credential is dated after now: %d, now %d", uc.IssuedAt, now.Unix())
	}
	ac.RevokeAt(pub, now)
	opKP, _, err := e.ks.Operator()
	if err != nil {
		t.Fatal(err)
	}
	signed, err := ac.Encode(opKP)
	if err != nil {
		t.Fatal(err)
	}
	pushAccountJWT(t, e, signed)

	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not close the open connection")
	}
	if nc, err := rw.connect(t, tok); !errors.Is(err, nats.ErrAuthorization) {
		if err == nil {
			nc.Close()
		}
		t.Fatalf("after the revocation by hand a new connection gives: %v", err)
	}
}
