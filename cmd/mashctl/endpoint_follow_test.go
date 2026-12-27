package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/mint"
	"github.com/bogworks/mash/internal/sap"
)

// keptCase is one refusal that keeps a .pending file: the file it keeps and the run that is refused.
type keptCase struct {
	pending string
	args    []string
	public  string // the public key file a person puts where a hint says PATH
}

// followKept runs the refused command and then each hint as printed, while a hint runs into a further refusal that keeps
// the file, at most steps times. It requires that the .pending file is then gone from its path: moved aside by a hint,
// with its bytes where the hint put it, or else finished by a run that succeeded.
func followKept(t *testing.T, h *fleetEnv, c keptCase, steps int) (hints []string) {
	t.Helper()
	was := mustRead(t, c.pending)
	_, se, code := h.run(c.args...)
	if code != 1 || gone(t, c.pending) {
		t.Fatalf("not a refusal that keeps the file: %d %q", code, se)
	}
	aside := "" // where a hint moved the .pending file
	for range steps {
		hint := hintLine(t, se)
		hints = append(hints, hint)
		if c.public != "" {
			hint = strings.Replace(hint, "--public-key PATH", "--public-key "+c.public, 1)
		}
		for _, step := range strings.Split(hint, " && ") {
			if w := strings.Fields(step); len(w) == 4 && w[0] == "mv" && strings.Trim(w[2], "'") == c.pending {
				aside = strings.Trim(w[3], "'")
			}
		}
		_, se, code = followHint(t, h, hint)
		if gone(t, c.pending) {
			switch {
			case aside != "":
				if gone(t, aside) || string(mustRead(t, aside)) != string(was) {
					t.Fatalf("%q: %s does not hold what was kept", hints, aside)
				}
				if code != 0 { // the command after && is part of the hint
					t.Fatalf("%q: the run after the move failed: %d %q", hints, code, se)
				}
			case code != 0:
				t.Fatalf("%q: the file is gone and the run failed: %d %q", hints, code, se)
			}
			return hints
		}
	}
	t.Fatalf("the file is still there after %q: %q", hints, se)
	return nil
}

// Every refusal that keeps a .pending file prints a hint that, followed as printed, finishes or clears the file.
func TestEndpointEveryKeptHintLeadsSomewhere(t *testing.T) {
	type env struct {
		t      *testing.T // the row's subtest: a fake set for it ends with it
		h      *fleetEnv
		staged string // the key staged by an earlier run
		seed   []byte
		a      sap.Address
		out    string // a join file's path
		file   string // a public key file of another key
		pub    string // its key
	}
	join := func(e env, verb string, more ...string) keptCase {
		return keptCase{pending: e.out + ".pending", args: append([]string{"endpoint", verb, e.a.String(), "--out", e.out}, more...)}
	}
	staged := func(e env, c keptCase) keptCase { mustWrite(e.t, c.pending, e.seed); return c }
	issued := func(e env, pub string) { // another address holds the key
		if _, err := enrollCreateFor(e.h, ad("elsewhere"), pub); err != nil {
			e.t.Fatal(err)
		}
	}
	// stoppedRotation is a reissue --public-key stopped after the directory moved to the key: its marker is left.
	stoppedRotation := func(e env) []byte {
		e.h.seed(e.a)
		if code := killAt(e.h, &epAfterEnroll, "endpoint", "reissue", e.a.String(), "--out", e.out, "--public-key", e.file); code != -1 {
			e.t.Fatalf("not stopped: %d", code)
		}
		return mustRead(e.t, e.out+".pending")
	}
	other, _, _ := epKey(t, t.TempDir(), "third")
	for _, c := range []struct {
		name  string
		steps int
		set   func(e env) keptCase
		first string // a part of the first hint
	}{
		{"create, output in the way", 1, func(e env) keptCase {
			mustWrite(e.t, e.out, []byte("keep me\n"))
			return staged(e, join(e, "create"))
		}, "mashctl endpoint create"},
		{"reissue, output in the way", 1, func(e env) keptCase {
			e.h.seed(e.a)
			mustWrite(e.t, e.out, []byte("keep me\n"))
			return staged(e, join(e, "reissue"))
		}, "mashctl endpoint reissue"},
		{"create, left over creds of this address and no record", 1, func(e env) keptCase {
			m, err := mint.Mint(e.h.keys(), e.a, nil)
			if err != nil {
				e.t.Fatal(err)
			}
			mustWrite(e.t, e.h.creds(e.a), m.Creds)
			pending := e.h.creds(e.a) + ".pending"
			mustWrite(e.t, pending, e.seed)
			return keptCase{pending: pending, args: []string{"endpoint", "create", e.a.String()}}
		}, "&& mashctl endpoint create"},
		{"create, the address exists", 1, func(e env) keptCase {
			e.h.seed(e.a)
			return staged(e, join(e, "create"))
		}, "mashctl endpoint reissue"},
		{"create, the address was deleted", 1, func(e env) keptCase {
			e.h.seed(e.a)
			if _, se, code := e.h.run("endpoint", "delete", e.a.String(), "--yes"); code != 0 {
				e.t.Fatalf("delete %q", se)
			}
			return staged(e, join(e, "create"))
		}, ".pending.old"},
		{"create, the staged key is another address's", 1, func(e env) keptCase {
			issued(e, e.staged)
			return staged(e, join(e, "create"))
		}, "&& mashctl endpoint create"},
		{"create, the staged key is another address's and this one exists", 2, func(e env) keptCase {
			issued(e, e.staged)
			e.h.seed(e.a)
			return staged(e, join(e, "create"))
		}, "mashctl endpoint reissue"},
		{"reissue, the staged key is another address's", 1, func(e env) keptCase {
			issued(e, e.staged)
			e.h.seed(e.a)
			return staged(e, join(e, "reissue"))
		}, "&& mashctl endpoint reissue"},
		{"create, the staged key was revoked", 1, func(e env) keptCase {
			fakeKeyRevoked(e.t, func(pub string) (bool, error) { return pub == e.staged, nil })
			return staged(e, join(e, "create"))
		}, "&& mashctl endpoint create"},
		{"reissue, the staged key was revoked", 1, func(e env) keptCase {
			e.h.seed(e.a)
			fakeKeyRevoked(e.t, func(pub string) (bool, error) { return pub == e.staged, nil })
			return staged(e, join(e, "reissue"))
		}, "&& mashctl endpoint reissue"},
		{"create --public-key, a staged key and no endpoint", 1, func(e env) keptCase {
			return staged(e, join(e, "create", "--public-key", e.file))
		}, "&& mashctl endpoint create"},
		{"create --public-key, a staged key", 1, func(e env) keptCase {
			e.h.seed(e.a)
			return staged(e, join(e, "create", "--public-key", e.file))
		}, "mashctl endpoint reissue"},
		{"create --public-key, a staged key and an output", 1, func(e env) keptCase {
			e.h.seed(e.a)
			mustWrite(e.t, e.out, []byte("keep me\n"))
			return staged(e, join(e, "create", "--public-key", e.file))
		}, "&& mashctl endpoint reissue"},
		{"create --public-key, a marker of another key and an output", 1, func(e env) keptCase {
			e.h.seed(e.a)
			mustWrite(e.t, e.out, []byte("keep me\n"))
			k := join(e, "create", "--public-key", e.file)
			mustWrite(e.t, k.pending, epMarker(other, e.a, false))
			return k
		}, ".pending.old && mashctl endpoint reissue"},
		{"reissue --public-key, a staged key and an output", 1, func(e env) keptCase {
			e.h.seed(e.a)
			mustWrite(e.t, e.out, []byte("keep me\n"))
			return staged(e, join(e, "reissue", "--public-key", e.file))
		}, "&& mashctl endpoint reissue"},
		{"create --public-key, a marker of another key", 1, func(e env) keptCase {
			e.h.seed(e.a)
			k := join(e, "reissue", "--public-key", e.file)
			k.args[1] = "create"
			mustWrite(e.t, k.pending, epMarker(other, e.a, false))
			return k
		}, "&& mashctl endpoint reissue"},
		{"create --public-key, the marker of a rotation the directory holds", 1, func(e env) keptCase {
			stoppedRotation(e)
			_, file, _ := epKey(e.t, e.t.TempDir(), "mine")
			// the person puts the stopped run's public key file in the hint, not the one of the refused create
			k := join(e, "create", "--public-key", file)
			k.public = e.file
			_, se, _ := e.h.run(k.args...)
			want := "mashctl endpoint reissue " + e.a.String() + " --out " + e.out + " --public-key PATH"
			if got := hintLine(e.t, se); got != want || !strings.Contains(squeezed(se), "thatreissuefinishesit") {
				e.t.Fatalf("hint %q, want %q: %q", got, want, se)
			}
			return k
		}, "--public-key PATH"},
		{"create --public-key, the marker of this key and the address exists", 1, func(e env) keptCase {
			e.h.seed(e.a)
			k := join(e, "create", "--public-key", e.file)
			mustWrite(e.t, k.pending, epMarker(e.pub, e.a, false))
			return k
		}, "mashctl endpoint reissue"},
		{"reissue, the creds file is in the way", 1, func(e env) keptCase {
			e.h.seed(e.a)
			mustWrite(e.t, e.h.creds(e.a), []byte("not creds\n"))
			pending := e.h.creds(e.a) + ".pending"
			mustWrite(e.t, pending, e.seed)
			return keptCase{pending: pending, args: []string{"endpoint", "reissue", e.a.String()}}
		}, "&& mashctl endpoint reissue"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, pub, seed := keptEnv(t)
			e := env{t: t, h: h, staged: pub, seed: seed, a: ad("follow"), out: filepath.Join(t.TempDir(), "f.join")}
			e.pub, e.file, _ = epKey(t, t.TempDir(), "given")
			k := c.set(e)
			if _, se, _ := h.run(k.args...); !strings.Contains(hintLine(t, se), c.first) {
				t.Fatalf("first hint %q, want one with %q", hintLine(t, se), c.first)
			}
			followKept(t, h, k, c.steps)
		})
	}
}
