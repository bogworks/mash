//go:build policy

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// noOperator is an apply fixture whose key store has no operator.nk.
func noOperator(t *testing.T) (*planFixture, *fakeEngine) {
	t.Helper()
	p := applyFixture(t)
	if err := os.Remove(filepath.Join(p.env["MASH_KEYS_DIR"], "operator.nk")); err != nil {
		t.Fatal(err)
	}
	f := &fakeEngine{}
	useEngine(t, f)
	return p, f
}

func wantStop(t *testing.T, dir, errb string) {
	t.Helper()
	want := "not applied: no operator key in " + dir + "; nothing was changed\n" +
		"  on your own servers, add \"operator_key\" to your setup file\n" +
		"  (a hosted account has no policy: the provider holds that key)\n" +
		"hint: mashctl init --config FILE\n"
	if utf8.RuneCountInString("not applied: no operator key in "+dir+"; nothing was changed") > 80 {
		tail := strings.SplitN(want, "\n", 2)[1]
		want = "not applied: no operator key in\n  " + dir + "; nothing was changed\n" + tail
		if utf8.RuneCountInString("  "+dir+"; nothing was changed") > 80 {
			want = "not applied: no operator key in\n  " + dir + "\n  nothing was changed\n" + tail
		}
	}
	if errb != want {
		t.Errorf("stderr %q\nwant %q", errb, want)
	}
	for _, l := range strings.Split(errb, "\n") {
		if utf8.RuneCountInString(l) > 80 && !strings.HasPrefix(l, "  /") {
			t.Errorf("line over 80 columns: %q", l)
		}
	}
}

func TestApplyNoOperatorKeyStopsFirst(t *testing.T) {
	for _, args := range [][]string{{"policy", "apply", "missing.json"}, {"policy", "apply", "--finish"}, {"policy", "apply", "missing.json", "--expect-generation", "1"}} {
		p, f := noOperator(t)
		out, errb, code := p.run(args...)
		if code != 1 || out != "" || f.calls != 0 || f.cfg.Owner != "" {
			t.Errorf("%v: exit %d out %q calls %d cfg %q", args, code, out, f.calls, f.cfg.Owner)
		}
		wantStop(t, p.env["MASH_KEYS_DIR"], errb)
	}
}

func TestApplyNoOperatorKeyJSON(t *testing.T) {
	for _, args := range [][]string{{"policy", "apply", "missing.json", "--json"}, {"policy", "apply", "--finish", "--json"}} {
		p, f := noOperator(t)
		out, errb, code := p.run(args...)
		if code != 1 || errb != "" || f.cfg.Owner != "" {
			t.Fatalf("%v: exit %d %q %q", args, code, out, errb)
		}
		if !strings.Contains(out, `"outcome":"refused"`) || !strings.Contains(out, "no operator key in") || !strings.Contains(out, "nothing was changed") {
			t.Errorf("%v: %s", args, out)
		}
	}
}

func TestApplyNoOperatorKeyLongDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("k", 40), strings.Repeat("d", 40))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := applyFixture(t)
	p.env["MASH_KEYS_DIR"] = dir
	f := &fakeEngine{}
	useEngine(t, f)
	_, errb, code := p.run("policy", "apply", "missing.json")
	if code != 1 || f.calls != 0 {
		t.Fatalf("exit %d", code)
	}
	wantStop(t, dir, errb)
	if !strings.HasPrefix(errb, "not applied: no operator key in\n  ") {
		t.Errorf("not folded: %q", errb)
	}
}

func wantReadStop(t *testing.T, dir, errb string) {
	t.Helper()
	head := "error: no operator key in " + dir + "\n"
	if utf8.RuneCountInString(head) > 81 {
		head = "error: no operator key in\n  " + dir + "\n"
	}
	want := head +
		"  on your own servers, add \"operator_key\" to your setup file\n" +
		"  (a hosted account has no policy: the provider holds that key)\n" +
		"hint: mashctl init --config FILE\n"
	if errb != want {
		t.Errorf("stderr %q\nwant %q", errb, want)
	}
	for _, l := range strings.Split(errb, "\n") {
		if utf8.RuneCountInString(l) > 80 && !strings.HasPrefix(l, "  /") {
			t.Errorf("line over 80 columns: %q", l)
		}
	}
}

func TestPlanShowNoOperatorKey(t *testing.T) {
	for _, args := range [][]string{{"policy", "plan", "policy.json"}, {"policy", "show"}} {
		p, f := noOperator(t)
		out, errb, code := p.run(args...)
		if code != 1 || out != "" || f.calls != 0 || f.cfg.Owner != "" {
			t.Errorf("%v: exit %d out %q calls %d cfg %q", args, code, out, f.calls, f.cfg.Owner)
		}
		wantReadStop(t, p.env["MASH_KEYS_DIR"], errb)
	}
}

func TestPlanShowNoOperatorKeyJSON(t *testing.T) {
	for _, args := range [][]string{{"policy", "plan", "policy.json", "--json"}, {"policy", "show", "--json"}} {
		p, f := noOperator(t)
		out, errb, code := p.run(args...)
		if code != 1 || errb != "" || f.cfg.Owner != "" {
			t.Fatalf("%v: exit %d %q %q", args, code, out, errb)
		}
		if !strings.Contains(out, `"error"`) || !strings.Contains(out, "no operator key in") || !strings.Contains(out, `"hint"`) {
			t.Errorf("%v: %s", args, out)
		}
	}
}

func TestPlanShowNoOperatorKeyLongDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("k", 40), strings.Repeat("d", 40))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"policy", "plan", "policy.json"}, {"policy", "show"}} {
		p := applyFixture(t)
		p.env["MASH_KEYS_DIR"] = dir
		f := &fakeEngine{}
		useEngine(t, f)
		_, errb, code := p.run(args...)
		if code != 1 || f.calls != 0 {
			t.Fatalf("exit %d", code)
		}
		wantReadStop(t, dir, errb)
		if !strings.HasPrefix(errb, "error: no operator key in\n  ") {
			t.Errorf("not folded: %q", errb)
		}
	}
}

func TestPlanOfflineAndCheckNeedNoOperatorKey(t *testing.T) {
	for _, args := range [][]string{{"policy", "plan", "policy.json", "--offline"}, {"policy", "check", "policy.json"}} {
		p, _ := noOperator(t)
		out, errb, code := p.run(args...)
		if code != 0 || strings.Contains(out+errb, "no operator key") {
			t.Errorf("%v: exit %d %q %q", args, code, out, errb)
		}
	}
}

// The folder of the key store is measured in terminal cells: one with characters of two cells moves to a line of its
// own when the line passes 80 columns.
func TestOperatorStopCountsCells(t *testing.T) {
	dir := "/" + strings.Repeat("鍵", 28)
	wideOnly(t, "error: no operator key in "+dir)
	if got, want := foldNoOperatorHead("error: ", "", dir, ""), "no operator key in\n  "+dir; got != want {
		t.Errorf("one line: %q, want %q", got, want)
	}
	long := "/" + strings.Repeat("鍵", 35)
	wideOnly(t, "  "+long+"; nothing was changed")
	if got, want := foldNoOperatorHead("not applied: ", "; nothing was changed", long, "\n  nothing was changed"),
		"no operator key in\n  "+long+"\n  nothing was changed"; got != want {
		t.Errorf("long tail: %q, want %q", got, want)
	}
}
