package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/sap"
)

// hintLine is the hint of an error as printed on stderr.
func hintLine(t *testing.T, se string) string {
	t.Helper()
	_, hint, ok := strings.Cut(se, "\nhint: ")
	if !ok {
		t.Fatalf("no hint: %q", se)
	}
	return strings.TrimSuffix(hint, "\n")
}

// followHint does what a hint says, step by step: move a file aside, never over another one, and run mashctl.
func followHint(t *testing.T, h *fleetEnv, hint string) (so, se string, code int) {
	t.Helper()
	for _, step := range strings.Split(hint, " && ") {
		w := strings.Fields(step)
		for i := range w {
			w[i] = strings.Trim(w[i], "'")
		}
		switch {
		case len(w) == 4 && w[0] == "mv" && w[1] == "-n":
			if !gone(t, w[3]) {
				t.Fatalf("%s would be written over", w[3])
			}
			mustMove(t, w[2], w[3])
		case len(w) > 1 && w[0] == "mashctl":
			so, se, code = h.run(w[1:]...)
		default:
			t.Fatalf("not a step a person can run: %q", step)
		}
	}
	return so, se, code
}

// keptEnv is a fleet, and the seed of a key staged by an earlier run.
func keptEnv(t *testing.T) (h *fleetEnv, pub string, seed []byte) {
	t.Helper()
	h = newFleetEnv(t)
	fakeRevoke(t, nil)
	fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
	pub, _, seed = epKey(t, t.TempDir(), "staged")
	if err := epPrepDir(filepath.Dir(h.creds(ad("any")))); err != nil {
		t.Fatal(err)
	}
	return h, pub, seed
}

// finished fails the test unless the run succeeded, nothing is staged at out any more and the directory names pub.
func finished(t *testing.T, h *fleetEnv, a sap.Address, out, pub, se string, code int) {
	t.Helper()
	if code != 0 || !gone(t, out+".pending") || userOf(t, h, a) != pub {
		t.Fatalf("after the hint: %d %q", code, se)
	}
}

// keptRefusal runs args and checks the refusal that names the kept .pending file, and its hint.
func keptRefusal(t *testing.T, h *fleetEnv, message, pending, hint string, args ...string) {
	t.Helper()
	_, se, code := h.run(args...)
	all := squeezed(se)
	if code != 1 || !strings.Contains(all, squeezed(message)) || !strings.Contains(all, squeezed("the .pending file was kept:"+pending)) {
		t.Fatalf("%d %q", code, se)
	}
	if got := hintLine(t, se); got != hint {
		t.Fatalf("hint %q, want %q", got, hint)
	}
	if gone(t, pending) {
		t.Fatal("the refusal removed the file")
	}
}

// Every refusal that keeps <out>.pending with "already exists" or "was deleted" says what finishes or clears it, and
// doing that works.
func TestEndpointKeptPendingHintsOfCreate(t *testing.T) {
	// Another file is at the output path: it is moved aside and the same run uses the staged key.
	t.Run("output-in-the-way", func(t *testing.T) {
		h, pub, seed := keptEnv(t)
		a, out := ad("way"), filepath.Join(t.TempDir(), "w.join")
		mustWrite(t, out+".pending", seed)
		mustWrite(t, out, []byte("keep me\n"))
		hint := "mv -n " + out + " " + out + ".old && mashctl endpoint create " + a.String() + " --out " + out
		keptRefusal(t, h, "already exists", out+".pending", hint, "endpoint", "create", a.String(), "--out", out)
		_, se, code := followHint(t, h, hint)
		finished(t, h, a, out, pub, se, code)
		if string(mustRead(t, out+".old")) != "keep me\n" {
			t.Error("the file in the way was not kept")
		}
	})
	// The address has another key: reissue takes the staged one.
	for _, join := range []bool{false, true} {
		t.Run(map[bool]string{false: "taken", true: "taken-join"}[join], func(t *testing.T) {
			h, pub, seed := keptEnv(t)
			a := ad("taken")
			other, _, _ := epKey(t, t.TempDir(), "other")
			if _, err := enrollCreateFor(h, a, other); err != nil {
				t.Fatal(err)
			}
			out, args := h.creds(a), []string{"endpoint", "create", a.String()}
			hint := "mashctl endpoint reissue " + a.String()
			if join {
				out = filepath.Join(t.TempDir(), "t.join")
				args, hint = append(args, "--out", out), hint+" --out "+out
			}
			mustWrite(t, out+".pending", seed)
			keptRefusal(t, h, "already exists", out+".pending", hint, args...)
			so, _, _ := h.run(append(args, "--json")...)
			var got struct{ Error, Hint string }
			if err := json.Unmarshal([]byte(so), &got); err != nil || got.Hint != hint {
				t.Fatalf("json: %v %q", err, so)
			}
			_, se, code := followHint(t, h, hint)
			finished(t, h, a, out, pub, se, code)
		})
	}
	// The creds file holds the endpoint's current creds, made since the staged key: reissue replaces them.
	t.Run("reissued-since", func(t *testing.T) {
		h, pub, seed := keptEnv(t)
		a := ad("since")
		h.seed(a)
		mustWrite(t, h.creds(a)+".pending", seed)
		hint := "mashctl endpoint reissue " + a.String()
		keptRefusal(t, h, "already exists", h.creds(a)+".pending", hint, "endpoint", "create", a.String())
		_, se, code := followHint(t, h, hint)
		finished(t, h, a, h.creds(a), pub, se, code)
	})
	// The output holds the staged key and the directory names another: the output is moved aside first.
	t.Run("output-of-a-key-not-the-endpoints", func(t *testing.T) {
		h, _, _ := keptEnv(t)
		a := ad("moved")
		args, out := stoppedRun(t, h, "create", a, true)
		staged := epStagedPub(out + ".pending")
		other, _, _ := epKey(t, t.TempDir(), "other")
		_, acct, err := h.keys().Account()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.adminOf().SetUser(context.Background(), a, acct, staged, other); err != nil {
			t.Fatal(err)
		}
		hint := "mv -n " + out + " " + out + ".old && mashctl endpoint reissue " + a.String() + " --out " + out
		keptRefusal(t, h, "already exists", out+".pending", hint, args...)
		_, se, code := followHint(t, h, hint)
		finished(t, h, a, out, staged, se, code)
	})
	// A deleted address cannot be used again: the file is moved aside, not removed.
	t.Run("deleted", func(t *testing.T) {
		h, _, seed := keptEnv(t)
		a := ad("deleted")
		h.seed(a)
		if _, se, code := h.run("endpoint", "delete", a.String(), "--yes"); code != 0 {
			t.Fatalf("delete %q", se)
		}
		pending := h.creds(a) + ".pending"
		mustWrite(t, pending, seed)
		hint := "mv -n " + pending + " " + pending + ".old"
		keptRefusal(t, h, "was deleted", pending, hint, "endpoint", "create", a.String())
		keptRefusal(t, h, "was deleted", pending, hint, "endpoint", "reissue", a.String())
		followHint(t, h, hint)
		if !gone(t, pending) || string(mustRead(t, pending+".old")) != string(seed) {
			t.Fatal("the seed was not moved aside")
		}
		if _, se, _ := h.run("endpoint", "create", a.String()); strings.Contains(se, "pending") {
			t.Errorf("still named: %q", se)
		}
	})
}

func TestEndpointKeptPendingHintsOfReissue(t *testing.T) {
	t.Run("output-in-the-way", func(t *testing.T) {
		h, pub, seed := keptEnv(t)
		a, out := ad("way"), filepath.Join(t.TempDir(), "w.join")
		h.seed(a)
		mustWrite(t, out+".pending", seed)
		mustWrite(t, out, []byte("keep me\n"))
		hint := "mv -n " + out + " " + out + ".old && mashctl endpoint reissue " + a.String() + " --out " + out
		keptRefusal(t, h, "already exists", out+".pending", hint, "endpoint", "reissue", a.String(), "--out", out)
		_, se, code := followHint(t, h, hint)
		finished(t, h, a, out, pub, se, code)
	})
	const another = "another run's staged file: it was kept and nothing was changed"
	// --public-key meets a staged key: a reissue that makes its own key finishes it. A marker of another key: it is
	// moved aside and the same command runs again.
	for _, what := range []string{"seed", "marker"} {
		t.Run(what, func(t *testing.T) {
			h, staged, seed := keptEnv(t)
			a, out := ad("other-"+what), filepath.Join(t.TempDir(), "p.join")
			h.seed(a)
			pub, file, _ := epKey(t, t.TempDir(), "mine")
			args := []string{"endpoint", "reissue", a.String(), "--out", out, "--public-key", file}
			content, want := seed, staged
			hint := "mashctl endpoint reissue " + a.String() + " --out " + out
			if what == "marker" {
				content, want = epMarker(staged, a, false), pub
				hint = "mv -n " + out + ".pending " + out + ".pending.old && mashctl endpoint reissue " + a.String() +
					" --out " + out + " --public-key " + file
			}
			mustWrite(t, out+".pending", content)
			_, se, code := h.run(args...)
			if code != 1 || !strings.Contains(squeezed(se), squeezed(another+out+".pending")) || hintLine(t, se) != hint {
				t.Fatalf("%d %q", code, se)
			}
			_, se, code = followHint(t, h, hint)
			finished(t, h, a, out, want, se, code)
		})
	}
}
