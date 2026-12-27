package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/sap"
)

// markerEnv is a fleet in which no key is revoked.
func markerEnv(t *testing.T) *fleetEnv {
	t.Helper()
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
	return h
}

// followPublic follows a hint as printed, with file where it says to put the public key file.
func followPublic(t *testing.T, h *fleetEnv, hint, file string) {
	t.Helper()
	if so, se, code := followHint(t, h, strings.Replace(hint, "--public-key PATH", "--public-key "+file, 1)); code != 0 {
		t.Fatalf("after %q: %d %q %q", hint, code, so, se)
	}
}

// A plain reissue beside a live marker and the join file its reissue wrote names that reissue: the join file is not
// called in the way.
func TestEndpointPlainReissueBesideAFinishedJoinAndItsMarker(t *testing.T) {
	h := markerEnv(t)
	a := ad("finished")
	h.seed(a)
	out := filepath.Join(t.TempDir(), "f.join")
	_, file, _ := epKey(t, t.TempDir(), "k")
	if code := killAt(h, &epBeforeVerify, "endpoint", "reissue", a.String(), "--out", out, "--public-key", file); code != -1 {
		t.Fatalf("not stopped: %d", code)
	}
	join := mustRead(t, out)
	hint := "mashctl endpoint reissue " + a.String() + " --out " + out + " --public-key PATH"
	for _, more := range [][]string{{"--dry-run"}, nil} {
		_, se, code := h.run(append([]string{"endpoint", "reissue", a.String(), "--out", out}, more...)...)
		want := hint
		if more != nil {
			want = "mashctl endpoint reissue " + a.String() + " --out " + out + " --dry-run --public-key PATH"
		}
		if code != 1 || !strings.Contains(squeezed(se), "stoppedreissue") || hintLine(t, se) != want {
			t.Fatalf("%d %q, want hint %q", code, se, want)
		}
	}
	if string(mustRead(t, out)) != string(join) {
		t.Fatal("the join file changed")
	}
	followPublic(t, h, hint, file)
}

// Beside a marker that no run can finish, create names what can work once it is moved aside: itself, the reissue of an
// endpoint that exists, or nothing for a deleted address.
func TestEndpointCreateBesideADeadMarker(t *testing.T) {
	for _, state := range []string{"exists", "deleted"} {
		for _, mode := range []string{"made-key", "public-key"} {
			t.Run(state+" "+mode, func(t *testing.T) {
				h := markerEnv(t)
				a := ad("dead")
				h.seed(a)
				if state == "deleted" {
					if _, se, code := h.run("endpoint", "delete", a.String(), "--yes"); code != 0 {
						t.Fatalf("delete: %d %q", code, se)
					}
				}
				out := filepath.Join(t.TempDir(), "d.join")
				args := []string{"endpoint", "create", a.String(), "--out", out}
				reissue := "mashctl endpoint reissue " + a.String() + " --out " + out
				if mode == "public-key" {
					_, file, _ := epKey(t, t.TempDir(), "k")
					args, reissue = append(args, "--public-key", file), reissue+" --public-key "+file
				}
				dead, _, _ := epKey(t, t.TempDir(), "dead")
				mustWrite(t, out+".pending", epMarker(dead, a, false))
				hint := "mv -n " + out + ".pending " + out + ".pending.old"
				if state == "exists" {
					hint += " && " + reissue
				}
				_, se, code := h.run(args...)
				if code != 1 || hintLine(t, se) != hint {
					t.Fatalf("%d %q, want hint %q", code, se, hint)
				}
				followPublic(t, h, hint, "")
			})
		}
	}
}

// The revoked staged key of a deleted address is moved aside, and no create is named.
func TestEndpointRevokedStagedKeyOfADeletedAddress(t *testing.T) {
	h, staged, seed := keptEnv(t)
	a := ad("gone-staged")
	h.seed(a)
	if _, se, code := h.run("endpoint", "delete", a.String(), "--yes"); code != 0 {
		t.Fatalf("delete: %d %q", code, se)
	}
	fakeKeyRevoked(t, func(p string) (bool, error) { return p == staged, nil })
	out := filepath.Join(t.TempDir(), "g.join")
	mustWrite(t, out+".pending", seed)
	_, se, code := h.run("endpoint", "create", a.String(), "--out", out)
	if code != 1 || hintLine(t, se) != "mv -n "+out+".pending "+out+".pending.old" {
		t.Fatalf("%d %q", code, se)
	}
	// The message says why no run follows, and asks for none.
	if all := squeezed(se); !strings.Contains(all, squeezed("the address was deleted and cannot be used again")) || strings.Contains(all, "runagain") {
		t.Fatalf("%q", se)
	}
}

// With a file in the way too, the staged key of a deleted address is what is moved aside: no run can follow.
func TestEndpointStagedKeyAndAFileOfADeletedAddress(t *testing.T) {
	for _, mode := range []string{"join", "creds"} {
		t.Run(mode, func(t *testing.T) {
			h, _, seed := keptEnv(t)
			a := ad("gone-both")
			h.seed(a)
			if _, se, code := h.run("endpoint", "delete", a.String(), "--yes"); code != 0 {
				t.Fatalf("delete: %d %q", code, se)
			}
			out, args := h.creds(a), []string{"endpoint", "create", a.String()}
			if mode == "join" {
				out = filepath.Join(t.TempDir(), "g.join")
				args = append(args, "--out", out)
			}
			mustWrite(t, out, []byte("keep me\n"))
			mustWrite(t, out+".pending", seed)
			_, se, code := h.run(args...)
			hint := "mv -n " + out + ".pending " + out + ".pending.old"
			if code != 1 || hintLine(t, se) != hint {
				t.Fatalf("%d %q, want hint %q", code, se, hint)
			}
			if _, se, code := followHint(t, h, hint); code != 0 || !gone(t, out+".pending") || string(mustRead(t, out)) != "keep me\n" {
				t.Fatalf("after the hint: %d %q", code, se)
			}
		})
	}
}

// A live marker beside the creds file: the reissue named has the --out that --public-key needs.
func TestEndpointLiveMarkerBesideTheCredsFile(t *testing.T) {
	for _, verb := range []string{"create", "reissue"} {
		t.Run(verb, func(t *testing.T) {
			h := markerEnv(t)
			a := ad("beside")
			h.seed(a)
			out := h.creds(a)
			_, file, _ := epKey(t, t.TempDir(), "k")
			if code := killAt(h, &epAfterEnroll, "endpoint", "reissue", a.String(), "--out", out, "--public-key", file); code != -1 {
				t.Fatalf("not stopped: %d", code)
			}
			_, se, code := h.run("endpoint", verb, a.String())
			if code != 1 || !strings.Contains(hintLine(t, se), "mashctl endpoint reissue "+a.String()+" --out "+out+" --public-key PATH") {
				t.Fatalf("%d %q", code, se)
			}
			followPublic(t, h, hintLine(t, se), file)
		})
	}
}

// A marker that goes while it is being judged refuses nothing and passes for no result: the run goes on, or fails.
func TestEndpointMarkerGoneWhileJudged(t *testing.T) {
	plant := func(t *testing.T, path string, a sap.Address) {
		pub, _, _ := epKey(t, t.TempDir(), "k")
		mustWrite(t, path, epMarker(pub, a, false))
	}
	goes := func(t *testing.T, path string) {
		epAtMarker = func() {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() { epAtMarker, epBeforeStage = nil, nil })
	}
	t.Run("create dry run", func(t *testing.T) {
		h := markerEnv(t)
		a := ad("vanish")
		out := filepath.Join(t.TempDir(), "v.join")
		plant(t, out+".pending", a)
		goes(t, out+".pending")
		so, se, code := h.run("endpoint", "create", a.String(), "--out", out, "--dry-run")
		if code != 0 || !strings.Contains(flat(so), "Would create endpoint "+a.String()) {
			t.Fatalf("%d %q %q", code, so, se)
		}
	})
	t.Run("reissue", func(t *testing.T) {
		h := markerEnv(t)
		a := ad("vanish-re")
		h.seed(a)
		out := h.creds(a)
		epBeforeStage = func() { epBeforeStage = nil; plant(t, out+".pending", a) }
		goes(t, out+".pending")
		so, se, code := h.run("endpoint", "reissue", a.String())
		if code != 1 || so != "" || hintLine(t, se) != "mashctl endpoint reissue "+a.String() {
			t.Fatalf("%d %q %q", code, so, se)
		}
		followPublic(t, h, hintLine(t, se), "")
	})
}
