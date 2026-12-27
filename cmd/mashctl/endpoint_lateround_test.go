package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
)

// jwtOnly replaces the join file at path, which holds creds, by one that holds their user JWT alone.
func jwtOnly(t *testing.T, path string) {
	t.Helper()
	var j joinFile
	if err := json.Unmarshal(mustRead(t, path), &j); err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.ParseDecoratedJWT([]byte(j.Creds))
	if err != nil {
		t.Fatal(err)
	}
	j.Creds, j.UserJWT = "", tok
	b, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, b)
}

// A run that made its own seed is finished only by an output that holds that seed: a join file with its user JWT alone
// keeps <out>.pending, the only other copy of the seed.
func TestEndpointOwnSeedNeedsAnOutputWithTheSeed(t *testing.T) {
	for _, c := range []string{"create", "create-rerun", "reissue"} {
		t.Run(c, func(t *testing.T) {
			h, _, _ := keptEnv(t)
			a := ad("jwtonly")
			out := filepath.Join(t.TempDir(), "j.join")
			args := []string{"endpoint", "create", a.String(), "--out", out}
			switch c {
			case "create":
				epAfterWrite = func() { jwtOnly(t, out) }
			case "create-rerun":
				args, out = stoppedRun(t, h, "create", a, true)
				epBeforeKeepCheck = func() { jwtOnly(t, out) }
			case "reissue":
				args = []string{"endpoint", "reissue", a.String(), "--out", out}
				h.seed(a)
				epBeforeVerify = func() { jwtOnly(t, out) }
			}
			t.Cleanup(func() { epBeforeKeepCheck, epBeforeVerify, epAfterWrite = nil, nil, nil })
			so, se, code := h.run(args...)
			want := "read back, does not hold its key, so " + out + ".pending was kept"
			if code != 1 || so != "" || !strings.Contains(squeezed(se), squeezed(want)) {
				t.Fatalf("%d %q %q", code, so, se)
			}
			if epStagedPub(out+".pending") != userOf(t, h, a) {
				t.Fatal("the seed of the endpoint's key is not kept")
			}
			epBeforeKeepCheck, epBeforeVerify, epAfterWrite = nil, nil, nil
			for range 3 {
				if _, se, code = followHint(t, h, hintLine(t, se)); code == 0 {
					break
				}
			}
			if code != 0 || !gone(t, out+".pending") {
				t.Fatalf("after the hints: %d %q", code, se)
			}
		})
	}
}

// A reissue --public-key that lost its marker and fails the read-back cannot be run again, since the directory names the
// key already: the hint is a create with the same address, output and public key.
func TestEndpointUnverifiedPublicKeyReissueWithoutItsMarker(t *testing.T) {
	h, _, _ := keptEnv(t)
	a := ad("nomarker")
	h.seed(a)
	out := filepath.Join(t.TempDir(), "n.join")
	pub, file, _ := epKey(t, t.TempDir(), "n")
	epBeforeVerify = func() {
		mustWrite(t, out, []byte("not a join file\n"))
		mustMove(t, out+".pending", out+".gone")
	}
	t.Cleanup(func() { epBeforeVerify = nil })
	_, se, code := h.run("endpoint", "reissue", a.String(), "--out", out, "--public-key", file)
	hint := "mashctl endpoint create " + a.String() + " --out " + out + " --public-key " + file
	if code != 1 || hintLine(t, se) != hint {
		t.Fatalf("%d %q, want hint %q", code, se, hint)
	}
	epBeforeVerify = nil
	_, se, code = followHint(t, h, hint)
	if code != 0 || userOf(t, h, a) != pub || !epOutHolds(out, a, true, pub) {
		t.Fatalf("after the hint: %d %q", code, se)
	}
}

// create --public-key beside its own marker for a deleted address: no key can be used there again, so the message says
// that the address was deleted and the hint only moves the marker.
func TestEndpointRefusedMarkedKeyOfADeletedAddress(t *testing.T) {
	for _, dry := range []bool{false, true} {
		t.Run(map[bool]string{false: "run", true: "dry-run"}[dry], func(t *testing.T) {
			h := markerEnv(t)
			a := ad("gone-marked")
			h.seed(a)
			if _, se, code := h.run("endpoint", "delete", a.String(), "--yes"); code != 0 {
				t.Fatalf("delete: %d %q", code, se)
			}
			out := filepath.Join(t.TempDir(), "g.join")
			pub, file, _ := epKey(t, t.TempDir(), "k")
			fakeKeyRevoked(t, func(p string) (bool, error) { return p == pub, nil })
			mustWrite(t, out+".pending", epMarker(pub, a, false))
			args := []string{"endpoint", "create", a.String(), "--out", out, "--public-key", file}
			if dry {
				args = append(args, "--dry-run")
			}
			_, se, code := h.run(args...)
			hint := "mv -n " + out + ".pending " + out + ".pending.old"
			if code != 1 || hintLine(t, se) != hint {
				t.Fatalf("%d %q, want hint %q", code, se, hint)
			}
			if !strings.Contains(squeezed(se), squeezed("the address was deleted and cannot be used again")) || strings.Contains(se, "new key") {
				t.Fatalf("%q", se)
			}
			if _, se, code = followHint(t, h, hint); code != 0 || !gone(t, out+".pending") {
				t.Fatalf("after the hint: %d %q", code, se)
			}
		})
	}
}

// A staged file that cannot be used, with the directory unreadable: the address may have no endpoint yet, so the hint
// runs the same create after the move, not a reissue.
func TestEndpointUnusableStagedKeyWithTheDirectoryUnread(t *testing.T) {
	h := markerEnv(t)
	a := ad("unread")
	out := filepath.Join(t.TempDir(), "u.join")
	mustWrite(t, out+".pending", []byte("no seed\n"))
	_, se, code := h.run("endpoint", "create", a.String(), "--out", out, "--server", "nats://127.0.0.1:1")
	hint := "mv -n " + out + ".pending " + out + ".pending.old && mashctl endpoint create " + a.String() + " --out " + out +
		" --server nats://127.0.0.1:1"
	if code != 1 || !strings.Contains(squeezed(se), "cannotusethestagedkey") || hintLine(t, se) != hint {
		t.Fatalf("%d %q, want hint %q", code, se, hint)
	}
	if _, err := os.Lstat(out + ".pending"); err != nil {
		t.Fatal("the refusal removed the file")
	}
}
