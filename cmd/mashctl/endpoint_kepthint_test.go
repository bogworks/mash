package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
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

// pkgDir is the folder of this package, taken before a test changes the working folder.
var pkgDir, _ = os.Getwd()

// mashBinDir is the folder mashBin built into, "" when it never ran; TestMain removes it.
var mashBinDir string

// mashBin is the mash command, built once: a hint that names it is run through its own dispatcher.
var mashBin = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "mashbin")
	if err != nil {
		return "", err
	}
	mashBinDir = dir
	bin := filepath.Join(dir, "mash")
	cmd := exec.Command("go", "build", "-o", bin, "../mash")
	cmd.Dir = pkgDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("go build: %v\n%s", err, out)
	}
	return bin, nil
})

// runMash runs mash in the current folder with nothing configured.
func runMash(t *testing.T, args ...string) (so, se string, code int) {
	t.Helper()
	bin, err := mashBin()
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	cmd := exec.Command(bin, args...)
	cmd.Env = []string{"HOME=" + t.TempDir()}
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		t.Fatal(err)
	}
	return out.String(), errb.String(), cmd.ProcessState.ExitCode()
}

// followHint does what a hint says, step by step: move a file aside, never over another one, and run mashctl or mash
// (in the current folder, so a test that follows a hint to mash changes to a temporary one first). A step that fails
// ends it.
func followHint(t *testing.T, h *fleetEnv, hint string) (so, se string, code int) {
	t.Helper()
	for _, step := range strings.Split(hint, " && ") {
		if code != 0 {
			break
		}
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
		case len(w) > 1 && w[0] == "mash":
			so, se, code = runMash(t, w[1:]...)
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
	// The same with an endpoint that is there: the file is moved aside and reissue takes the staged key.
	t.Run("output-in-the-way-of-an-endpoint", func(t *testing.T) {
		h, pub, seed := keptEnv(t)
		a, out := ad("way-there"), filepath.Join(t.TempDir(), "w.join")
		h.seed(a)
		mustWrite(t, out+".pending", seed)
		mustWrite(t, out, []byte("keep me\n"))
		hint := "mv -n " + out + " " + out + ".old && mashctl endpoint reissue " + a.String() + " --out " + out
		keptRefusal(t, h, "already exists", out+".pending", hint, "endpoint", "create", a.String(), "--out", out)
		_, se, code := followHint(t, h, hint)
		finished(t, h, a, out, pub, se, code)
	})
	// The endpoint has the staged key: the same create finishes.
	t.Run("output-in-the-way-of-its-own-key", func(t *testing.T) {
		h, pub, seed := keptEnv(t)
		a, out := ad("way-own"), filepath.Join(t.TempDir(), "w.join")
		if _, err := enrollCreateFor(h, a, pub); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, out+".pending", seed)
		mustWrite(t, out, []byte("keep me\n"))
		hint := "mv -n " + out + " " + out + ".old && mashctl endpoint create " + a.String() + " --out " + out
		keptRefusal(t, h, "already exists", out+".pending", hint, "endpoint", "create", a.String(), "--out", out)
		_, se, code := followHint(t, h, hint)
		finished(t, h, a, out, pub, se, code)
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

// create --public-key refuses beside another run's .pending as reissue --public-key does, live and in a dry run, before
// anything is sent. A staged key's hint is a reissue with its own key; a marker is moved aside.
func TestEndpointCreatePublicKeyKeepsAnothersPending(t *testing.T) {
	for _, what := range []string{"seed", "marker"} {
		for _, dry := range []bool{true, false} {
			name := fmt.Sprintf("%s-dry-%v", what, dry)
			t.Run(name, func(t *testing.T) {
				h, staged, seed := keptEnv(t)
				a, out := ad("cpk"), filepath.Join(t.TempDir(), "p.join")
				pub, file, _ := epKey(t, t.TempDir(), "mine")
				content, want := seed, staged
				if what == "seed" { // the reissue of the hint is of an endpoint that is there
					h.seed(a)
				} else {
					content, want = epMarker(staged, a, false), pub
				}
				mustWrite(t, out+".pending", content)
				args := []string{"endpoint", "create", a.String(), "--out", out, "--public-key", file}
				again := "mashctl endpoint create " + a.String() + " --out " + out + " --public-key " + file
				hint := "mashctl endpoint reissue " + a.String() + " --out " + out
				if dry {
					args, again, hint = append(args, "--dry-run"), again+" --dry-run", hint+" --dry-run"
				}
				if what == "marker" {
					hint = "mv -n " + out + ".pending " + out + ".pending.old && " + again
				}
				issued, before := len(h.issued()), epSnapshot(t, h, h.dir, filepath.Dir(out))
				_, se, code := h.run(args...)
				refusal := "another run's staged file: it was kept and nothing was changed" + out + ".pending"
				if code != 1 || !strings.Contains(squeezed(se), squeezed(refusal)) || hintLine(t, se) != hint {
					t.Fatalf("%d %q, want hint %q", code, se, hint)
				}
				if len(h.issued()) != issued || epSnapshot(t, h, h.dir, filepath.Dir(out)) != before {
					t.Fatal("the refusal changed something")
				}
				_, se, code = followHint(t, h, hint)
				if dry {
					if code != 0 || len(h.issued()) != issued {
						t.Fatalf("after the hint: %d %q", code, se)
					}
					return
				}
				finished(t, h, a, out, want, se, code)
			})
		}
	}
}

// The endpoint already has the key given to create, so a reissue would refuse it: once another run's marker is moved
// aside the same create finishes.
func TestEndpointCreateWithTheEndpointsOwnKeyBesideAnothersMarker(t *testing.T) {
	h, other, _ := keptEnv(t)
	a, out := ad("own-key"), filepath.Join(t.TempDir(), "p.join")
	pub, file, _ := epKey(t, t.TempDir(), "mine")
	if _, err := enrollCreateFor(h, a, pub); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, out+".pending", epMarker(other, a, false))
	args := []string{"endpoint", "create", a.String(), "--out", out, "--public-key", file}
	_, se, code := h.run(args...)
	hint := "mv -n " + out + ".pending " + out + ".pending.old && mashctl " + strings.Join(args, " ")
	if code != 1 || hintLine(t, se) != hint {
		t.Fatalf("%d %q, want hint %q", code, se, hint)
	}
	_, se, code = followHint(t, h, hint)
	finished(t, h, a, out, pub, se, code)
}

// The hint that finishes a stopped reissue names --out once, and names it when the marker is beside the creds file,
// whatever text the values of the other flags hold.
func TestEndpointStoppedReissueHintNamesOutOnce(t *testing.T) {
	for _, what := range []string{"dash-join-file", "out-in-a-global-flag"} {
		t.Run(what, func(t *testing.T) {
			h := newFleetEnvAt(t, filepath.Join(t.TempDir(), "work --out folder"))
			fakeRevoke(t, nil)
			fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
			a := ad("once")
			h.seed(a)
			_, file, _ := epKey(t, t.TempDir(), "mine")
			args := []string{"endpoint", "reissue", a.String()}
			var out, want string
			if what == "dash-join-file" {
				t.Chdir(t.TempDir())
				out = "-x.join"
				args = append(args, "--public-key", file, "--out=-x.join")
				want = "mashctl endpoint reissue " + a.String() + " --out=-x.join --public-key PATH"
			} else {
				// The join file is at the creds path, so the marker is beside the creds file.
				out = h.creds(a)
				args = append(args, "--config-dir", h.dir)
				mustMove(t, out, out+".was")
				want = " --out " + shellQuote(out) + " --public-key PATH"
			}
			mustWrite(t, out+".pending", epMarker(userOf(t, h, a), a, false))
			_, se, code := h.run(args...)
			got := hintLine(t, se)
			if code != 1 || (what == "dash-join-file" && got != want) || !strings.HasSuffix(got, want) {
				t.Fatalf("%d hint %q, want %q", code, got, want)
			}
		})
	}
}

// A run that wrote its output and could not remove <out>.pending is no success: the key left there would be taken by the
// next reissue in place of a new one. The hint moves it aside.
func TestEndpointPendingThatCannotBeRemoved(t *testing.T) {
	for _, c := range []string{"create", "reissue", "create-rerun"} {
		for _, join := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s-join-%v", c, join), func(t *testing.T) {
				h := newFleetEnv(t)
				fakeRevoke(t, nil)
				fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
				a := ad("stuck")
				verb, done := "create", "created"
				args, out := []string{"endpoint", "create", a.String()}, h.creds(a)
				if join {
					out = filepath.Join(t.TempDir(), "s.join")
					args = append(args, "--out", out)
				}
				switch c {
				case "create-rerun":
					args, out = stoppedRun(t, h, verb, a, join)
				case "reissue":
					verb, done, args[1] = "reissue", "reissued", "reissue"
					h.seed(a)
				}
				pending := out + ".pending"
				// A folder that is not empty stands in for a file that cannot be removed.
				epAtRemove = func(removed bool) {
					if removed {
						return
					}
					mustMove(t, pending, filepath.Join(t.TempDir(), "was.pending"))
					if err := os.Mkdir(pending, 0o700); err != nil {
						t.Fatal(err)
					}
					mustWrite(t, filepath.Join(pending, "x"), nil)
				}
				t.Cleanup(func() { epAtRemove = nil })
				so, se, code := h.run(args...)
				want := "error: endpoint " + a.String() + " was " + done + " and " + out + " was written, but " + pending +
					" could not be removed: directory not empty"
				if code != 1 || so != "" || !strings.Contains(squeezed(se), squeezed(want)) {
					t.Fatalf("%d %q %q", code, so, se)
				}
				if got := hintLine(t, se); got != "mv -n "+pending+" "+pending+".old" {
					t.Fatalf("hint %q", got)
				}
				if gone(t, out) || gone(t, pending) {
					t.Fatal("the output or the pending file is gone")
				}
			})
		}
	}
}

// A hint never writes over a file that was moved aside before: it takes the first free name.
func TestEndpointAsideHintTakesAFreeName(t *testing.T) {
	h, staged, _ := keptEnv(t)
	a, out := ad("free"), filepath.Join(t.TempDir(), "f.join")
	h.seed(a)
	pub, file, _ := epKey(t, t.TempDir(), "mine")
	mustWrite(t, out+".pending", epMarker(staged, a, false))
	aside := out + ".pending.old"
	mustWrite(t, aside, []byte("first\n"))
	mustWrite(t, aside+".1", []byte("second\n"))
	args := []string{"endpoint", "reissue", a.String(), "--out", out, "--public-key", file}
	_, se, code := h.run(args...)
	hint := "mv -n " + out + ".pending " + aside + ".2 && mashctl " + strings.Join(args, " ")
	if code != 1 || hintLine(t, se) != hint {
		t.Fatalf("%d %q, want hint %q", code, se, hint)
	}
	_, se, code = followHint(t, h, hint)
	finished(t, h, a, out, pub, se, code)
	if string(mustRead(t, aside)) != "first\n" || string(mustRead(t, aside+".1")) != "second\n" {
		t.Error("an earlier file was written over")
	}
}

// A staged key that was revoked is kept, and the hint moves it aside and runs the same command, which makes a new key.
func TestEndpointStagedRevokedHint(t *testing.T) {
	for _, verb := range []string{"create", "reissue"} {
		t.Run(verb, func(t *testing.T) {
			h, staged, seed := keptEnv(t)
			fakeKeyRevoked(t, func(pub string) (bool, error) { return pub == staged, nil })
			a, out := ad("revoked-"+verb), filepath.Join(t.TempDir(), "r.join")
			if verb == "reissue" {
				h.seed(a)
			}
			pending := out + ".pending"
			mustWrite(t, pending, seed)
			args := []string{"endpoint", verb, a.String(), "--out", out}
			_, se, code := h.run(args...)
			hint := "mv -n " + pending + " " + pending + ".old && mashctl " + strings.Join(args, " ")
			if code != 1 || !strings.Contains(squeezed(se), "wasrevoked") || hintLine(t, se) != hint {
				t.Fatalf("%d %q, want hint %q", code, se, hint)
			}
			_, se, code = followHint(t, h, hint)
			if code != 0 || !gone(t, pending) || userOf(t, h, a) == staged || string(mustRead(t, pending+".old")) != string(seed) {
				t.Fatalf("after the hint: %d %q", code, se)
			}
		})
	}
}

// No mashctl hint removes or overwrites a file: none begins with rm, and a suggested mv has -n, in the source and in
// the golden refusals.
func TestEndpointNoHintRemovesAFile(t *testing.T) {
	// a step of a hint, its first or one after &&
	removes := regexp.MustCompile(`(^|&& *)(rm|remove|delete) `)
	movesOver := regexp.MustCompile(`(^|&& *)mv ([^-]|-[^n])`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if l, ok := n.(*ast.BasicLit); ok && l.Kind == token.STRING {
				if s, err := strconv.Unquote(l.Value); err == nil && (s == "rm" || removes.MatchString(s) || movesOver.MatchString(s)) {
					t.Errorf("%s: %q", fset.Position(l.Pos()), s)
				}
			}
			return true
		})
	}
	golden, err := os.ReadFile("testdata/endpoint_refusals.golden.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`(?m)(?:hint: |"hint": *")([^"\n]*)`).FindAllSubmatch(golden, -1) {
		if hint := string(m[1]); removes.MatchString(hint) || movesOver.MatchString(hint) {
			t.Errorf("a golden hint removes or writes over a file: %q", hint)
		}
	}
}
