package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// appliedOnly is the real resolver with one more revocation of pub in the records the servers apply, and in no stored
// copy.
type appliedOnly struct {
	apply.NATS
	change func(tok string) string
}

func (a appliedOnly) AppliedAll(ctx context.Context, account string) (map[string]apply.Applied, error) {
	m, err := a.NATS.AppliedAll(ctx, account)
	for id, v := range m {
		if v.Loaded() {
			v.JWT = a.change(v.JWT)
			m[id] = v
		}
	}
	return m, err
}

// create and reissue sign a supplied key only after a read of every server's account JWT, stored over the full window
// and applied. A real server answers; the revocation is added to what it says, by the resolver. A refusal writes
// nothing, and an account-wide revocation only dates the new credential.
func TestEndpointSuppliedKeyRevocationRead(t *testing.T) {
	for _, verb := range []string{"create", "reissue"} {
		t.Run(verb, func(t *testing.T) {
			w := newConfWorld(t, true)
			env := func(k string) string { return w.a.env[k] }
			cfg, err := loadCtlConfig(env, config.LookupFromFunc(env), true)
			if err != nil {
				t.Fatal(err)
			}
			keys, _, err := epAccountOf(cfg, env)
			if err != nil {
				t.Fatal(err)
			}
			nc, err := connectSys(cfg, "", env)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(nc.Close)
			real := apply.NATS{Conn: nc, Inventory: serverCount(cfg)}
			addr, err := sap.ParseAddress("acme.demo.bob")
			if err != nil {
				t.Fatal(err)
			}
			old := ""
			if verb == "reissue" {
				w.do("endpoint", "create", addr.String())
				if old, _, err = w.adm.UserOf(w.ctx, addr); err != nil {
					t.Fatal(err)
				}
			}
			// withEntry is tok with a revocation of who at at.
			withEntry := func(tok, who string, at time.Time) string {
				c, err := jwt.DecodeAccountClaims(tok)
				if err != nil {
					t.Error(err)
					return tok
				}
				if c.Revocations == nil {
					c.Revocations = jwt.RevocationList{}
				}
				c.Revocations.Revoke(who, at)
				op, _, err := keys.Operator()
				if err != nil {
					t.Error(err)
					return tok
				}
				out, err := c.Encode(op)
				if err != nil {
					t.Error(err)
				}
				return out
			}
			// only the resolver is replaced, under the production reads of one key and of the key to be signed
			var resolver apply.Resolver
			prev := readResolver
			t.Cleanup(func() { readResolver = prev })
			readResolver = func(*nats.Conn, int) apply.Resolver { return resolver }
			past, ahead := time.Now().Add(-time.Hour).Truncate(time.Second), time.Now().Add(time.Hour).Truncate(time.Second)
			// the successful case is last: it makes the endpoint, or moves it to a new key
			for _, c := range []struct {
				name     string
				resolver func(pub string) apply.Resolver
				want     string // of the refusal; empty when the command succeeds
			}{
				{"slow copy", func(pub string) apply.Resolver {
					_, acct, err := keys.Account()
					if err != nil {
						t.Fatal(err)
					}
					toks, err := real.LookupAll(context.Background(), acct, apply.LookupFullWindow)
					if err != nil || len(toks) == 0 {
						t.Fatal(toks, err)
					}
					return slowCopy{NATS: real, copy: withEntry(toks[0], pub, past), on: func() bool { return true }, pushes: new(int)}
				}, "was revoked"},
				{"applied only", func(pub string) apply.Resolver {
					return appliedOnly{NATS: real, change: func(tok string) string { return withEntry(tok, pub, past) }}
				}, "was revoked"},
				{"account-wide ahead", func(string) apply.Resolver {
					return accountWide{NATS: real, t: t, keys: keys, at: ahead}
				}, "this machine's clock is behind the revocation of the key"},
				{"account-wide past", func(string) apply.Resolver {
					return accountWide{NATS: real, t: t, keys: keys, at: past}
				}, ""},
			} {
				kp, err := nkeys.CreateUser()
				if err != nil {
					t.Fatal(err)
				}
				pub, err := kp.PublicKey()
				if err != nil {
					t.Fatal(err)
				}
				resolver = c.resolver(pub)
				out := filepath.Join(t.TempDir(), "x.join")
				r := w.run("endpoint", verb, addr.String(), "--out", out, "--public-key", pubFile(t, pub))
				if c.want == "" {
					raw, err := os.ReadFile(out)
					if r.code != 0 || err != nil {
						t.Fatalf("%s: %d %q %q %v", c.name, r.code, r.out, r.errs, err)
					}
					var j struct {
						UserJWT string `json:"user_jwt"`
					}
					if err := json.Unmarshal(raw, &j); err != nil {
						t.Fatal(err)
					}
					uc, err := jwt.DecodeUserClaims(j.UserJWT)
					if err != nil || uc.Subject != pub || uc.IssuedAt <= past.Unix() {
						t.Errorf("%s: %+v %v", c.name, uc, err)
					}
					continue
				}
				if r.code != 1 || r.out != "" || !strings.Contains(flat(r.errs), c.want) {
					t.Errorf("%s: %d %q %q", c.name, r.code, r.out, r.errs)
				}
				if !gone(t, out) || !gone(t, out+".pending") {
					t.Errorf("%s: a file was written", c.name)
				}
				if _, found, err := w.adm.IssuedByKey(w.ctx, pub); err != nil || found {
					t.Errorf("%s: issue record %v %v", c.name, found, err)
				}
				if cur, _, err := w.adm.UserOf(w.ctx, addr); cur != old || (old == "" && !errors.Is(err, admin.ErrNoRecord)) {
					t.Errorf("%s: the directory names %q, was %q (%v)", c.name, cur, old, err)
				}
			}
		})
	}
}

// A run killed after its output was written, then an account-wide revocation as late as the output's credential: the
// rerun replaces the output with a credential issued later. The staged key has no entry of its own.
func TestEndpointStagedRerunAfterAnAccountWideRevocation(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	for _, verb := range []string{"create", "reissue"} {
		for _, join := range []bool{true, false} {
			name := verb + "-creds"
			if join {
				name = verb + "-join"
			}
			t.Run(name, func(t *testing.T) {
				fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
				a := ad("aw-" + name)
				args, out := stoppedRun(t, h, verb, a, join)
				iat := outIat(t, out, a, join)
				cutoff := time.Unix(iat, 0)
				fakeRevocations(t, func(string) (apply.KeyRevocationTimes, error) {
					return apply.KeyRevocationTimes{Latest: cutoff, Earliest: cutoff, Any: true, All: true}, nil
				})
				passSecond(iat)
				if so, se, code := h.run(args...); code != 0 || !gone(t, out+".pending") {
					t.Fatalf("%d %q %q", code, so, se)
				}
				if now := outIat(t, out, a, join); now <= iat {
					t.Errorf("iat %d is not later than the revocation %d", now, iat)
				}
			})
		}
	}
}

// reissueStore is every entry of the issue record and of the directory, with its revision, and the bytes of each of
// files ("" for one that is not there).
func reissueStore(t *testing.T, w againWorld, files ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, bucket := range []string{store.IssuedBucket, store.DirectoryBucket} {
		kv, err := w.js.KeyValue(w.ctx, bucket)
		if err != nil {
			t.Fatal(err)
		}
		keys, err := kv.Keys(w.ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			e, err := kv.Get(w.ctx, k)
			if err != nil {
				t.Fatal(err)
			}
			out[bucket+" "+k] = fmt.Sprintf("%d %s", e.Revision(), e.Value())
		}
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		out[f] = string(raw)
	}
	return out
}

// A reissue of a supplied or a staged key reads once: the key to be signed and the earlier keys together. When another
// command made a key an earlier one after that read, the reissue is refused with nothing changed, and the same command
// run again cancels it. When the earlier keys could not be listed for the read, none is checked or cancelled.
func TestEndpointReissueReadsOnce(t *testing.T) {
	const refusal = "another command changed the keys of this endpoint meanwhile; nothing was changed"
	for _, c := range []struct {
		name                                   string
		staged, late, unlisted, markered, json bool
	}{
		{name: "public-key"},
		{name: "staged", staged: true},
		{name: "public-key with a late earlier key", late: true},
		{name: "public-key with a late earlier key, json", late: true, json: true},
		{name: "public-key with a late earlier key and a marker", late: true, markered: true},
		{name: "staged with a late earlier key", staged: true, late: true},
		{name: "public-key with no list", unlisted: true},
		{name: "staged with no list", staged: true, unlisted: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, old, calls := reissuedAlice(t)
			cur, addr := w.key(againAlice), againAddr(t, againAlice)
			args := []string{"endpoint", "reissue", againAlice}
			var pub string
			// the files a refusal must leave as they are
			files := []string{w.credsPath(againAlice), w.credsPath(againAlice) + ".pending"}
			if c.staged {
				p, seed, _, err := epStageKey(w.credsPath(againAlice) + ".pending")
				if err != nil {
					t.Fatal(err)
				}
				clear(seed)
				pub = p
			} else {
				kp, err := nkeys.CreateUser()
				if err != nil {
					t.Fatal(err)
				}
				if pub, err = kp.PublicKey(); err != nil {
					t.Fatal(err)
				}
				out := filepath.Join(t.TempDir(), "x.join")
				args = append(args, "--out", out, "--public-key", pubFile(t, pub))
				files = append(files, out, out+".pending")
				if c.markered { // as a run stopped before the directory moved leaves it
					if err := epWriteNew(out+".pending", epMarker(pub, addr, false)); err != nil {
						t.Fatal(err)
					}
				}
			}
			command := "mashctl " + strings.Join(args, " ")
			if c.json {
				args = append(args, "--json")
			}
			lk, err := nkeys.CreateUser()
			if err != nil {
				t.Fatal(err)
			}
			lateKey, err := lk.PublicKey()
			if err != nil {
				t.Fatal(err)
			}
			answer := func(k string) (apply.KeyRevocationTimes, error) {
				if k == pub {
					return apply.KeyRevocationTimes{}, nil
				}
				return lostOnly(old, lateKey)(k)
			}
			fakeRevocations(t, answer)
			lists := 0
			prevList := epEarlierKeys
			t.Cleanup(func() { epEarlierKeys = prevList })
			epEarlierKeys = func(ctx context.Context, adm *admin.Admin, a sap.Address, m *store.Retired, exclude ...string) (map[string]time.Time, []error, error) {
				lists++
				if c.unlisted && lists == 1 {
					return nil, nil, errors.New("the list failed")
				}
				return prevList(ctx, adm, a, m, exclude...)
			}
			one, all := keyRevokedAt, keysRevokedAt
			singles := 0
			keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, k string, how revRead) (apply.KeyRevocationTimes, error) {
				singles++
				return one(ctx, cfg, env, n, k, how)
			}
			var more, first [][]string
			keysRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, ks []string) (map[string]apply.KeyRevocationTimes, error) {
				more = append(more, slices.Clone(ks))
				return all(ctx, cfg, env, n, ks)
			}
			late := c.late
			var before map[string]string // as the other command left it, during the read
			signingRevokedAt = func(ctx context.Context, _ config.Config, _ func(string) string, _ int, p string, earlier []string) (map[string]apply.KeyRevocationTimes, error) {
				first = append(first, append([]string{p}, earlier...))
				out := map[string]apply.KeyRevocationTimes{}
				for _, k := range append([]string{p}, earlier...) {
					rev, err := answer(k)
					if err != nil {
						return nil, err
					}
					out[k] = rev
				}
				if late {
					late = false
					if err := w.adm.RecordIssuedChecked(w.ctx, store.Issued{PublicKey: lateKey, Address: addr.Flat(), Owner: addr.Owner,
						Kind: store.IssuedEndpoint, Tags: []string{}, IssuedAt: time.Now().UTC().Format(time.RFC3339)}); err != nil {
						t.Error(err)
					}
					ctl.MarkRevoked(ctx, w.adm, lateKey, time.Now(), io.Discard)
					before = reissueStore(t, w, files...)
				}
				return out, nil
			}
			r := w.run(args...)
			read := []string{pub, old}
			if c.unlisted {
				read = []string{pub}
			}
			if singles != 0 || len(first) != 1 || !slices.Equal(first[0], read) || len(more) != 0 {
				t.Errorf("%d reads of one key, combined reads %v, further reads %v, want only one of %v", singles, first, more, read)
			}
			lost := []string{old}
			if c.late {
				said := r.out == "" && strings.Contains(flat(r.errs), "error: "+refusal+" hint: "+command)
				if c.json {
					var j struct{ Error, Hint string }
					said = json.Unmarshal([]byte(r.out), &j) == nil && j.Error == refusal && j.Hint == command
				}
				t.Logf("refusal, exit %d:\n%s%s", r.code, r.out, r.errs)
				if r.code != 1 || !said {
					t.Fatalf("%d %q %q", r.code, r.out, r.errs)
				}
				if len(*calls) != 0 {
					t.Errorf("revocations %v", *calls)
				}
				if after := reissueStore(t, w, files...); !maps.Equal(before, after) {
					t.Errorf("changed:\n%q\nwas\n%q", after, before)
				}
				if r = w.run(args...); r.code != 0 {
					t.Fatalf("again: %d %q %q", r.code, r.out, r.errs)
				}
				lost = append(lost, lateKey)
				slices.Sort(lost)
				if len(first) != 2 || len(more) != 0 || singles != 0 {
					t.Errorf("again: %d reads of one key, combined reads %v, further reads %v", singles, first, more)
				}
			} else if r.code != 0 {
				t.Fatalf("%d %q %q", r.code, r.out, r.errs)
			}
			warned := strings.Contains(flat(r.errs), "warning: earlier keys of "+againAlice+" were not checked: the list failed")
			if warned != c.unlisted {
				t.Errorf("warned %v: %q", warned, r.errs)
			}
			if c.unlisted {
				lost = nil
				if lists != 1 {
					t.Errorf("%d lists", lists)
				}
			}
			if len(*calls) != 1 || !slices.Equal((*calls)[0].users, append([]string{cur}, lost...)) {
				t.Errorf("calls %v, want %v", *calls, append([]string{cur}, lost...))
			}
		})
	}
}

// The read of a supplied key and the earlier keys, against a real server: the lost cancellation is made again.
func TestEndpointReissueSuppliedKeyCancelsALostEarlierKey(t *testing.T) {
	w := newAgainWorld(t)
	w.do("endpoint", "create", againAlice)
	k1, creds1 := w.key(againAlice), w.keepCreds(againAlice)
	w.do("endpoint", "reissue", againAlice)
	w.setRevocation(k1, 0)
	if !w.accepts(creds1) {
		t.Fatal("the lost revocation did not bring the credential back")
	}
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	pub, err := kp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	r := w.run("endpoint", "reissue", againAlice, "--out", filepath.Join(t.TempDir(), "x.join"), "--public-key", pubFile(t, pub), "--json")
	var j map[string]any
	if r.code != 0 || json.Unmarshal([]byte(r.out), &j) != nil || j["cancelled_again"] != 1.0 {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	if w.accepts(creds1) {
		t.Error("the earlier credential still works")
	}
}
