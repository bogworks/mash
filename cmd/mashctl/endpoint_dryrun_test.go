package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
)

const reissueWouldAgainLine = "Would cancel an earlier key of acme.demo.alice again: a server still accepts it\n"

// A dry run of reissue says which earlier keys the real run would cancel again, and cancels nothing.
func TestEndpointReissueDryRunSaysWhatIsCancelledAgain(t *testing.T) {
	const would = "Would reissue credentials for acme.demo.alice\nMail acme.demo.alice sent that is not read yet would be refused.\nLet the receivers read it first.\n"
	w, first, calls := reissuedAlice(t)
	second, issued := w.key(againAlice), w.issuedRevisions()
	fakeRevocations(t, lostOnly(first))
	if r := w.run("endpoint", "reissue", againAlice, "--dry-run"); r.code != 0 || r.out != would+reissueWouldAgainLine {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	var j map[string]any
	r := w.run("endpoint", "reissue", againAlice, "--dry-run", "--json")
	if r.code != 0 || json.Unmarshal([]byte(r.out), &j) != nil || j["cancelled_again"] != 1.0 || j["dry_run"] != true {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	fakeRevocations(t, lostOnly())
	if r := w.run("endpoint", "reissue", againAlice, "--dry-run"); r.code != 0 || r.out != would {
		t.Fatalf("nothing lost: %d %q %q", r.code, r.out, r.errs)
	}
	if len(*calls) != 0 || w.key(againAlice) != second || !maps.Equal(issued, w.issuedRevisions()) || !gone(t, w.credsPath(againAlice)+".pending") {
		t.Fatalf("changed: %v", *calls)
	}

	w.do("endpoint", "reissue", againAlice)
	fakeRevocations(t, lostOnly(first, second))
	const both = "Would cancel 2 earlier keys of acme.demo.alice again: a server still accepts them"
	if r := w.run("endpoint", "reissue", againAlice, "--dry-run"); r.code != 0 || !strings.HasPrefix(r.out, would) || !strings.Contains(flat(r.out), both) {
		t.Fatalf("two lost: %d %q %q", r.code, r.out, r.errs)
	}
}

// A dry run that would finish a stopped reissue leaves the staged key and names the lost earlier key.
func TestEndpointReissueDryRunOfAStoppedRun(t *testing.T) {
	for _, ownKey := range []bool{true, false} {
		t.Run(map[bool]string{true: "own key", false: "public key"}[ownKey], func(t *testing.T) {
			w := newAgainWorld(t)
			calls := fakeRevoke(t, nil)
			args, out, old, _ := stoppedReissue(t, w, ownKey)
			*calls = nil
			cur := w.key(againAlice)
			fakeRevocations(t, func(p string) (apply.KeyRevocationTimes, error) {
				if p == cur {
					return apply.KeyRevocationTimes{}, nil
				}
				return lostOnly(old)(p)
			})
			before, err := os.ReadFile(out + ".pending")
			if err != nil {
				t.Fatal(err)
			}
			r := w.run(append(args, "--dry-run")...)
			if r.code != 0 || !strings.HasSuffix(r.out, reissueWouldAgainLine) || len(*calls) != 0 {
				t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
			}
			if after, err := os.ReadFile(out + ".pending"); err != nil || string(after) != string(before) {
				t.Fatalf("the pending file changed: %v", err)
			}
			w.do(args...)
			if len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{old}) {
				t.Fatalf("the real run: %v", *calls)
			}
		})
	}
}

// What stops the real run of reissue stops its dry run, in the same words.
func TestEndpointReissueDryRunRefusesAsTheRealRunDoes(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		setup      func(t *testing.T, w againWorld, old string)
	}{
		{"a server does not answer", "server s2 did not answer", func(t *testing.T, _ againWorld, _ string) {
			fakeRevocations(t, func(string) (apply.KeyRevocationTimes, error) {
				return apply.KeyRevocationTimes{}, errors.New("server s2 did not answer")
			})
		}},
		{"the server set", "only 1 of 2 servers", func(t *testing.T, _ againWorld, _ string) {
			prev := checkServerSet
			checkServerSet = func(context.Context, config.Config, func(string) string, int) error {
				return errors.New("only 1 of 2 servers answered")
			}
			t.Cleanup(func() { checkServerSet = prev })
		}},
		{"an earlier key issued in the future", "in the future", func(t *testing.T, w againWorld, old string) {
			rec, found, err := w.adm.IssuedByKey(w.ctx, old)
			if err != nil || !found {
				t.Fatal(found, err)
			}
			rec.IssuedAt = time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
			raw, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			w.put(old, raw)
		}},
		{"a creds file of another key", "", func(t *testing.T, w againWorld, _ string) {
			w.do("endpoint", "create", "acme.demo.carol")
			raw, err := os.ReadFile(w.credsPath("acme.demo.carol"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(w.credsPath(againAlice), raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"a revoked staged key", "was revoked", func(t *testing.T, w againWorld, _ string) {
			if _, seed, _, err := epStageKey(w.credsPath(againAlice) + ".pending"); err != nil {
				t.Fatal(err)
			} else {
				clear(seed)
			}
			fakeRevocations(t, lostOnly())
		}},
		{"a staged file that is no seed", "does not hold a seed", func(t *testing.T, w againWorld, _ string) {
			if err := os.WriteFile(w.credsPath(againAlice)+".pending", []byte("UABC\nacme.demo.alice\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"a staged seed that others can read", "exposes the seed", func(t *testing.T, w againWorld, _ string) {
			pending := w.credsPath(againAlice) + ".pending"
			if _, seed, _, err := epStageKey(pending); err != nil {
				t.Fatal(err)
			} else {
				clear(seed)
			}
			if err := os.Chmod(pending, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"a staged key that only the issue record calls revoked", "has been revoked", func(t *testing.T, w againWorld, old string) {
			staged, seed, _, err := epStageKey(w.credsPath(againAlice) + ".pending")
			if err != nil {
				t.Fatal(err)
			}
			clear(seed)
			rec, found, err := w.adm.IssuedByKey(w.ctx, old)
			if err != nil || !found {
				t.Fatal(found, err)
			}
			rec.PublicKey, rec.RevokedAt = staged, time.Now().UTC().Format(time.RFC3339)
			raw, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			w.put(staged, raw)
			fakeRevocations(t, func(p string) (apply.KeyRevocationTimes, error) {
				if p == staged {
					return apply.KeyRevocationTimes{}, nil
				}
				return lostOnly()(p)
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, old, calls := reissuedAlice(t)
			tc.setup(t, w, old)
			dry := w.run("endpoint", "reissue", againAlice, "--dry-run")
			real := w.run("endpoint", "reissue", againAlice)
			if real.code != 1 || dry.code != 1 || dry.out != "" || !sameButDryRun(dry.errs, real.errs) || !strings.Contains(flat(dry.errs), tc.want) {
				t.Errorf("real: %d %q\ndry: %d %q %q", real.code, real.errs, dry.code, dry.out, dry.errs)
			}
			if len(*calls) != 0 {
				t.Errorf("revoked: %v", *calls)
			}
		})
	}
}

// The check whether a staged key is revoked needs the system credentials: when they cannot be read, create, reissue
// and their dry runs say so.
func TestStagedKeyUnreadableSystemCreds(t *testing.T) {
	stub := checkServerSet
	t.Cleanup(func() { checkServerSet = stub })
	w := newConfWorld(t, true)
	w.do("endpoint", "create", "acme.demo.bob")
	env := func(k string) string { return w.a.env[k] }
	cfg, err := loadCtlConfig(env, config.LookupFromFunc(env), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cfg.SysCreds); err != nil {
		t.Fatal(err)
	}
	want := "error: cannot read " + cfg.SysCreds + "; nothing was changed\nhint: mashctl doctor\n"
	asked, read := false, signingRevokedAt
	t.Cleanup(func() { signingRevokedAt = read })
	signingRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, servers int, pub string, earlier []string) (map[string]apply.KeyRevocationTimes, error) {
		asked = true
		return read(ctx, cfg, env, servers, pub, earlier)
	}
	for _, args := range [][]string{{"create", "acme.demo.alice"}, {"reissue", "acme.demo.bob"}} {
		kp, err := nkeys.CreateUser()
		if err != nil {
			t.Fatal(err)
		}
		seed, err := kp.Seed()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(w.a.env["MASH_CONFIG_DIR"], args[1]+".creds.pending"), append(seed, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		// The check of the server set needs the same credentials, and reissue asks it first: with it stubbed out, the
		// check of the staged key is what meets them.
		for _, live := range []bool{false, true} {
			checkServerSet = stub
			if live {
				checkServerSet = checkServerSetLive
			}
			for _, extra := range [][]string{nil, {"--dry-run"}} {
				asked = false
				r := w.run(append([]string{"endpoint", args[0], args[1]}, extra...)...)
				if args[0] == "reissue" && asked == live {
					t.Errorf("%v %v, live server set check %v: the staged key was checked: %v, want %v", args, extra, live, asked, !live)
				}
				if r.code != 1 || r.out != "" || !strings.HasSuffix(unkept(unfold(r.errs)), want) {
					t.Errorf("%v %v, live server set check %v: %d %q %q, want %q", args, extra, live, r.code, r.out, r.errs, want)
				}
			}
		}
	}
}

// Two things stop this create: the clock, and a key that was issued to another address. The dry run names the one that
// the real run meets first.
func TestEndpointCreateDryRunAsksInTheOrderOfTheRealRun(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	dir := t.TempDir()
	_, file, _ := epKey(t, dir, "one")
	create := func(name string, extra ...string) (string, string, int) {
		return h.run(append([]string{"endpoint", "create", ad(name).String(), "--out", filepath.Join(dir, name+".join"), "--public-key", file}, extra...)...)
	}
	if _, se, code := create("order-first"); code != 0 {
		t.Fatal(se)
	}
	prev := keyRevokedAt
	t.Cleanup(func() { keyRevokedAt = prev })
	keyRevokedAt = func(context.Context, config.Config, func(string) string, int, string, revRead) (apply.KeyRevocationTimes, error) {
		at := time.Now().Add(time.Hour) // the entry for every key: the key has none of its own
		return apply.KeyRevocationTimes{Latest: at, Earliest: at, Any: true, All: true}, nil
	}
	_, real, code := create("order-second")
	so, dry, dryCode := create("order-second", "--dry-run")
	if code != 1 || dryCode != 1 || so != "" || !sameButDryRun(dry, real) || !strings.Contains(flat(real), "this machine's clock is behind") {
		t.Errorf("real: %d %q\ndry: %d %q %q", code, real, dryCode, so, dry)
	}
}

// sameButDryRun says whether a dry run answered as the real run did. A command to run again keeps --dry-run, so where
// the real answer names an endpoint command the dry one has that flag in it, and differs in nothing else.
func sameButDryRun(dry, real string) bool {
	if !strings.Contains(real, "mashctl endpoint ") {
		return dry == real
	}
	return strings.Count(dry, " --dry-run") == 1 && strings.Replace(dry, " --dry-run", "", 1) == real
}
