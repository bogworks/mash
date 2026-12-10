package main

// The runner of the wide-* output cases of spec/next.json (ADR 0164, planned output; issues #2421 and #2425): the cases
// that show what a command prints when a name, a path or a message does not fit in 80 columns. The specification writes
// them with placeholders, <address> (a 64-character address), <path> (a long file) and <config dir> (a long folder);
// each runner builds the scenario the case describes, runs the command in process as the other conformance tests do
// (the embedded server of confWorld, or no server), and substitutes the real values in the case's text before it is
// compared exactly with the case's stream and exit code. No line of what was printed passes 80 columns, except a path
// alone on its line and a command to paste.
//
// A case the build does not print yet is listed in wideUnimplemented: the test runs it and skips it while it differs;
// once the build prints it, the case passes and the test fails until the entry is removed. The issue is the case's
// own. A case whose scenario cannot be built in a unit test is listed in wideSkipped with the reason. The guard test
// fails for a wide-* case of the specification that has neither a runner nor an entry there.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type wideCase struct {
	ID     string `json:"id"`
	Where  string `json:"where"`
	Case   string `json:"case"`
	Text   string `json:"text"`
	Stream string `json:"stream"`
	Exit   int    `json:"exit"`
	Issue  string `json:"issue"`
}

// wideSpecCases are the wide-* cases of spec/next.json, wherever they stand in the document.
func wideSpecCases(t *testing.T) []wideCase {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "spec", "next.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("spec/next.json: %v", err)
	}
	var out []wideCase
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if id, _ := x["id"].(string); strings.HasPrefix(id, "wide-") {
				raw, _ := json.Marshal(x)
				var c wideCase
				if err := json.Unmarshal(raw, &c); err != nil {
					t.Fatal(err)
				}
				out = append(out, c)
			}
			for _, e := range x {
				walk(e)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(doc)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// wideRan is what a runner returns: the run, and the pairs (placeholder, real value) to substitute in the case's text.
type wideRan struct {
	ran  confRan
	subs []string
	// part: the case's text is a part of stdout (the case shows one row of a longer report)
	part bool
	// anyExit: the exit code is not compared. The case is a warning printed before the command connects, and the
	// server named in it (env.example) cannot be reached from a test, so the command fails after printing it.
	anyExit bool
}

// wideUnimplemented: the cases the build does not print yet (the issue is the case's own).
var wideUnimplemented = map[string]bool{}

// wideSkipped: the cases that cannot be built in a unit test, with the reason.
var wideSkipped = map[string]string{}

var wideRunners = map[string]func(t *testing.T) wideRan{}

// wideWorld is a server set up by mashctl init for owner acme, with the configuration folder dir (the default when
// dir is empty), and the folds of stderr kept.
func wideWorld(t *testing.T, dir string) *confWorld {
	t.Helper()
	rawStderr = true
	t.Cleanup(func() { rawStderr = false })
	w := newConfWorld(t, false)
	if dir != "" {
		w.a.env["MASH_CONFIG_DIR"] = dir
	}
	if _, e, c := w.a.init(); c != 0 {
		t.Fatalf("init: %d %s", c, e)
	}
	return w
}

// wideServers makes servers the servers of the world's config.json.
func wideServers(t *testing.T, w *confWorld, servers ...string) {
	t.Helper()
	cfg := filepath.Join(w.a.env["MASH_CONFIG_DIR"], "config.json")
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m["servers"] = servers
	b, _ = json.Marshal(m)
	if err := os.WriteFile(cfg, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// wideBare runs args with no server: env is the environment (and the configuration folder a fresh one), config the
// text of its config.json.
func wideBare(t *testing.T, env map[string]string, config string, args ...string) wideRan {
	t.Helper()
	rawStderr = true
	t.Cleanup(func() { rawStderr = false })
	d := t.TempDir()
	e := map[string]string{"HOME": d, "MASH_CONFIG_DIR": d}
	for k, v := range env {
		e[k] = v
	}
	if config != "" {
		if err := os.WriteFile(filepath.Join(d, "config.json"), []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out, errb bytes.Buffer
	code := runEnv(args, func(k string) string { return e[k] }, &out, &errb)
	return wideRan{ran: confRan{out.String(), errb.String(), code}}
}

// wideProblems compares a run with the case: the stream and the exit code exactly, the other stream empty (a warning
// stands beside a result on stdout, which is not read), and no line over 80 columns.
func wideProblems(c wideCase, r wideRan) []string {
	var p []string
	text := c.Text
	if len(r.subs) > 0 {
		text = strings.NewReplacer(r.subs...).Replace(text)
	}
	want := text + "\n"
	if r.ran.code != c.Exit && !r.anyExit {
		p = append(p, fmt.Sprintf("exit: want %d, got %d", c.Exit, r.ran.code))
	}
	got, other, otherName := r.ran.out, r.ran.errs, "stderr"
	if c.Stream == "stderr" {
		got, other, otherName = r.ran.errs, r.ran.out, "stdout"
	}
	switch {
	case r.part:
		if !strings.Contains(got, want) {
			p = append(p, fmt.Sprintf("%s: want it to hold %q, got %q", c.Stream, want, got))
		}
	case got != want:
		p = append(p, fmt.Sprintf("%s: want %q, got %q", c.Stream, want, got))
	}
	if other != "" && !r.part && !(c.Stream == "stderr" && c.Exit == 0) {
		p = append(p, fmt.Sprintf("%s: want nothing, got %q", otherName, other))
	}
	for _, o := range []string{r.ran.out, r.ran.errs} {
		for _, l := range strings.Split(o, "\n") {
			if len([]rune(l)) <= 80 || strings.HasPrefix(l, "hint: ") || strings.HasPrefix(l, "  MASH_") {
				continue
			}
			if f := strings.Fields(l); len(f) == 1 && strings.HasPrefix(l, " ") {
				continue
			}
			p = append(p, fmt.Sprintf("line passes 80 columns (%d): %q", len([]rune(l)), l))
		}
	}
	return p
}

func TestWideOutputCases(t *testing.T) {
	for _, c := range wideSpecCases(t) {
		c := c
		t.Run(c.ID, func(t *testing.T) {
			if why, ok := wideSkipped[c.ID]; ok {
				t.Skipf("%s: %s", c.ID, why)
			}
			run, ok := wideRunners[c.ID]
			if !ok {
				t.Fatalf("%s: no runner, and not in wideSkipped: a wide case is not left unrun", c.ID)
			}
			p := wideProblems(c, run(t))
			if wideUnimplemented[c.ID] {
				if len(p) == 0 {
					t.Fatalf("%s prints as the case says: the build has it. Remove it from wideUnimplemented (%s)", c.ID, c.Issue)
				}
				t.Skipf("%s: known-unimplemented, %s: %v", c.ID, c.Issue, p)
			}
			for _, l := range p {
				t.Error(l)
			}
		})
	}
}

// A wide-* case of the specification needs a runner (or a reason it has none): a new case cannot be added unrun.
func TestWideEveryCaseHasARunner(t *testing.T) {
	cases := wideSpecCases(t)
	if len(cases) == 0 {
		t.Fatal("no wide-* case in spec/next.json")
	}
	seen := map[string]bool{}
	for _, c := range cases {
		seen[c.ID] = true
		_, run := wideRunners[c.ID]
		_, skip := wideSkipped[c.ID]
		if !run && !skip {
			t.Errorf("%s has no runner in conformance_wide_test.go and no reason in wideSkipped", c.ID)
		}
		if run && skip {
			t.Errorf("%s is both run and skipped", c.ID)
		}
		if wideUnimplemented[c.ID] && !run {
			t.Errorf("%s is known-unimplemented but has no runner", c.ID)
		}
		if c.Issue == "" {
			t.Errorf("%s names no issue", c.ID)
		}
	}
	for id := range wideUnimplemented {
		if !seen[id] {
			t.Errorf("%s is in wideUnimplemented but is no case of the specification", id)
		}
	}
	for id := range wideRunners {
		if !seen[id] {
			t.Errorf("a runner for %s, which is no case of the specification", id)
		}
	}
	for id := range wideSkipped {
		if !seen[id] {
			t.Errorf("%s is in wideSkipped but is no case of the specification", id)
		}
	}
}

func init() {
	reg := func(id string, f func(t *testing.T) wideRan) { wideRunners[id] = f }
	dirOf := func(w *confWorld) string { return w.a.env["MASH_CONFIG_DIR"] }
	addrSub := func(addr string) []string { return []string{"<address>", addr} }

	reg("wide-create-done", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		return wideRan{ran: w.run("endpoint", "create", confLongAddr), subs: []string{"<address>", confLongAddr, "<config dir>", dirOf(w)}}
	})
	reg("wide-create-creds-path", func(t *testing.T) wideRan {
		d := longDir(t, 100)
		w := wideWorld(t, d)
		return wideRan{ran: w.run("endpoint", "create", "acme.demo.bob"), subs: []string{"<config dir>", d}}
	})
	reg("wide-create-dry-run", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		return wideRan{ran: w.run("endpoint", "create", confLongAddr, "--dry-run"), subs: addrSub(confLongAddr)}
	})
	reg("wide-address-exists", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		w.do("endpoint", "create", confLongAddr)
		return wideRan{ran: w.run("endpoint", "create", confLongAddr), subs: addrSub(confLongAddr)}
	})
	reg("wide-address-deleted", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		w.do("endpoint", "create", confLongAddr)
		w.do("endpoint", "delete", confLongAddr, "--yes")
		return wideRan{ran: w.run("endpoint", "create", confLongAddr), subs: addrSub(confLongAddr)}
	})
	reg("wide-file-exists", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		p := filepath.Join(longDir(t, 100), "join.json")
		if err := os.WriteFile(p, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return wideRan{ran: w.run("endpoint", "create", "acme.demo.bob", "--out", p), subs: []string{"<path>", p}}
	})
	reg("wide-file-appeared", func(t *testing.T) wideRan {
		d := longDir(t, 100)
		w := wideWorld(t, d)
		p := filepath.Join(d, "acme.demo.bob.creds")
		epAfterEnroll = func() { os.WriteFile(p, []byte("x\n"), 0o600) }
		t.Cleanup(func() { epAfterEnroll = nil })
		return wideRan{ran: w.run("endpoint", "create", "acme.demo.bob"), subs: []string{"<path>", p}}
	})
	reg("wide-file-appeared-reissue", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		w.do("endpoint", "create", "acme.demo.bob")
		aux := longDir(t, 100)
		_, pub, _ := epKey(t, aux, "bob")
		p := filepath.Join(aux, "join.json")
		epAfterEnroll = func() { os.WriteFile(p, []byte("x\n"), 0o600) }
		t.Cleanup(func() { epAfterEnroll = nil })
		// a reissue that writes a join file can only be run again with its own --out and --public-key, so the hint of
		// the case ("mashctl endpoint reissue acme.demo.bob") carries them here
		retry := "hint: mashctl endpoint reissue acme.demo.bob"
		return wideRan{ran: w.run("endpoint", "reissue", "acme.demo.bob", "--public-key", pub, "--out", p), subs: []string{"<path>", p, retry, retry + " --out " + p + " --public-key " + pub}}
	})
	reg("wide-public-key-invalid", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		aux := longDir(t, 100)
		bad := filepath.Join(aux, "bad.pub")
		if err := os.WriteFile(bad, []byte("not a key\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return wideRan{ran: w.run("endpoint", "create", "acme.demo.bob", "--out", filepath.Join(aux, "o.join"), "--public-key", bad), subs: []string{"<path>", bad}}
	})
	reg("wide-public-key-unreadable", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		aux := longDir(t, 100)
		none := filepath.Join(aux, "none.pub")
		return wideRan{ran: w.run("endpoint", "create", "acme.demo.bob", "--out", filepath.Join(aux, "o.join"), "--public-key", none), subs: []string{"<path>", none}}
	})
	reg("wide-no-endpoint", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		return wideRan{ran: w.run("endpoint", "show", confLongAddr), subs: addrSub(confLongAddr)}
	})
	reg("wide-reissue-done", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		w.do("endpoint", "create", confLongAddr)
		return wideRan{ran: w.run("endpoint", "reissue", confLongAddr), subs: addrSub(confLongAddr)}
	})
	reg("wide-reissue-dry-run", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		w.do("endpoint", "create", confLongAddr)
		return wideRan{ran: w.run("endpoint", "reissue", confLongAddr, "--dry-run"), subs: addrSub(confLongAddr)}
	})
	reg("wide-suspended", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		w.do("endpoint", "create", confLongAddr)
		return wideRan{ran: w.run("endpoint", "suspend", confLongAddr), subs: addrSub(confLongAddr)}
	})
	reg("wide-updated", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		w.do("endpoint", "create", confLongAddr)
		return wideRan{ran: w.run("endpoint", "set", confLongAddr, "role=builder"), subs: addrSub(confLongAddr)}
	})
	reg("wide-would-update", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		w.do("endpoint", "create", confLongAddr)
		return wideRan{ran: w.run("endpoint", "set", confLongAddr, "role=builder", "--dry-run"), subs: addrSub(confLongAddr)}
	})
	reg("wide-deleted", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		// made with --out, so no key or creds file is kept here and the command has nothing more to say
		w.do("endpoint", "create", confLongAddr, "--out", filepath.Join(t.TempDir(), "join.json"))
		return wideRan{ran: w.run("endpoint", "delete", confLongAddr, "--yes"), subs: addrSub(confLongAddr)}
	})
	reg("wide-would-delete", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		w.do("endpoint", "create", confLongAddr)
		return wideRan{ran: w.run("endpoint", "delete", confLongAddr, "--dry-run"), subs: addrSub(confLongAddr)}
	})
	reg("wide-bad-address", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		return wideRan{ran: w.run("endpoint", "create", "Not An Address")}
	})
	reg("wide-bad-prefix", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		return wideRan{ran: w.run("endpoint", "list", "Not A Prefix")}
	})
	wideSkipped["wide-status-long-server"] = "the server address must be 40 characters or more and answer: the embedded server is at 127.0.0.1 and a long host name cannot be made to resolve in a unit test"
	reg("wide-doctor-detail", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		w.do("endpoint", "create", "acme.demo.bob")
		cfg := filepath.Join(dirOf(w), "config.json")
		b, err := os.ReadFile(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		delete(m, "system_creds")
		b, _ = json.Marshal(m)
		if err := os.WriteFile(cfg, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return wideRan{ran: w.run("doctor"), part: true}
	})
	reg("wide-init-setup-key", func(t *testing.T) wideRan {
		w := newConfWorld(t, false)
		rawStderr = true
		t.Cleanup(func() { rawStderr = false })
		w.a.vals["owner"] = nil
		b, err := os.ReadFile(w.a.setupPath())
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(longDir(t, 100), "setup.yaml")
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return wideRan{ran: w.run("init", "--config", p), subs: []string{"<path>", p}}
	})
	reg("wide-init-setup-read", func(t *testing.T) wideRan {
		w := newConfWorld(t, false)
		rawStderr = true
		t.Cleanup(func() { rawStderr = false })
		p := filepath.Join(longDir(t, 100), "setup.yaml")
		return wideRan{ran: w.run("init", "--config", p), subs: []string{"<path>", p}}
	})
	reg("wide-env-override", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		wideServers(t, w, "tls://file.example:4222")
		w.a.env["MASH_SERVER"] = "tls://env.example:4222"
		w.a.env["MASH_ENDPOINT"] = "acme.demo.alice" // the warning is given inside a session: an endpoint named by the shell
		w.a.env["MASH_STATE_DIR"] = t.TempDir()      // the warning prints once per session: a new state folder is a new session
		return wideRan{ran: w.run("endpoint", "create", "acme.demo.bob", "--dry-run"), part: true, anyExit: true}
	})
	reg("wide-session-warning", func(t *testing.T) wideRan {
		w := wideWorld(t, "")
		wideServers(t, w, "tls://env.example:4222") // the same server: no override to warn of
		w.a.env["MASH_SERVER"] = "tls://env.example:4222"
		w.a.env["MASH_LAUNCH_TOKEN"] = "x"
		w.a.env["MASH_STATE_DIR"] = t.TempDir()
		return wideRan{ran: w.run("endpoint", "create", "acme.demo.bob", "--dry-run"), part: true, anyExit: true}
	})
	reg("wide-skip-env", func(t *testing.T) wideRan {
		return wideBare(t, map[string]string{"MASH_INSECURE_PLAINTEXT": "1"}, "", "status")
	})
	reg("wide-config-insecure-plaintext", func(t *testing.T) wideRan {
		return wideBare(t, nil, `{"insecure_plaintext":true}`, "status")
	})
	reg("wide-name-rule-file-unreadable", func(t *testing.T) wideRan {
		return wideBare(t, map[string]string{"MASH_NAME_RULE_FILE": "/srv/mash/rules/the-organization-wide-name-rules/current/name-rule.yaml"}, "", "status")
	})
	reg("wide-removed-command", func(t *testing.T) wideRan {
		return wideBare(t, nil, "", "add")
	})
	reg("wide-flag-value", func(t *testing.T) wideRan {
		return wideBare(t, nil, "", "--endpoint", "--json", "status")
	})
}
