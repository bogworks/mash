package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// noInboxFixture is an endpoint o.g.alice whose record exists and whose inbox stream is gone, and o.g.bob who is whole.
func noInboxFixture(t *testing.T) *auditFixture {
	t.Helper()
	f := newAuditEnv(t)
	f.endpoint(t, ad("alice"))
	f.endpoint(t, ad("bob"))
	if err := f.js.DeleteStream(context.Background(), ad("alice").InboxStream()); err != nil {
		t.Fatal(err)
	}
	return f
}

// fits80 fails the test when a line of s passes 80 columns.
func fits80(t *testing.T, what, s string) {
	t.Helper()
	for _, l := range strings.Split(s, "\n") {
		if utf8.RuneCountInString(l) > 80 {
			t.Errorf("%s: a line passes 80 columns: %q", what, l)
		}
	}
}

// noOldInboxWords fails the test when s has any of the wording an endpoint with no inbox used to get.
func noOldInboxWords(t *testing.T, what, s string) {
	t.Helper()
	for _, old := range []string{"no inbox stream", "inbox-o_g_alice", "o_g_alice", "in the directory", "and its empty inbox", "waiting:", "record has no inbox", "endpoint show o.g.alice"} {
		if strings.Contains(s, old) {
			t.Errorf("%s: still says %q: %q", what, old, s)
		}
	}
}

func TestNoInboxDoctor(t *testing.T) {
	f := noInboxFixture(t)
	out, errb, code := ctlRun(t, f.e, "doctor")
	want := "endpoints  FAIL  o.g.alice has no inbox, so it cannot receive mail\n"
	if code != 1 || !strings.Contains(out, want) || errb != "hint: mashctl endpoint delete o.g.alice\n" {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	fits80(t, "doctor", out+errb)
	noOldInboxWords(t, "doctor", out+errb)
	_, by, code := doctorJSON(t, f.run(t))
	c := by["endpoints"]
	if code != 1 || c.State != "fail" || c.Detail != "o.g.alice has no inbox, so it cannot receive mail" || c.Fix == nil || *c.Fix != "mashctl endpoint delete o.g.alice" {
		t.Fatalf("%d %+v", code, c)
	}
}

func TestNoInboxDoctorSeveral(t *testing.T) {
	f := noInboxFixture(t)
	if err := f.js.DeleteStream(context.Background(), ad("bob").InboxStream()); err != nil {
		t.Fatal(err)
	}
	_, by, _ := doctorJSON(t, f.run(t))
	c := by["endpoints"]
	if c.Detail != "2 endpoint records have no inbox, so they cannot receive mail: o.g.alice, o.g.bob" || c.Fix == nil || *c.Fix != "mashctl endpoint delete o.g.alice" {
		t.Fatalf("%+v", c)
	}
	out, errb, _ := ctlRun(t, f.e, "doctor")
	fits80(t, "doctor several", out+errb)
	if !strings.Contains(out, "2 endpoint records have no inbox, so they cannot receive mail:") {
		t.Errorf("%q", out)
	}
}

func TestNoInboxShow(t *testing.T) {
	f := noInboxFixture(t)
	out, errb, code := ctlRun(t, f.e, "endpoint", "show", "o.g.alice")
	if code != 0 || errb != "" || !strings.Contains(out, "\ninbox:      missing\n") || !strings.HasPrefix(out, "address:    o.g.alice\nstate:      offline\n") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	fits80(t, "show", out)
	noOldInboxWords(t, "show", out)
	out, _, _ = ctlRun(t, f.e, "endpoint", "show", "o.g.alice", "--json")
	var j map[string]any
	if err := json.Unmarshal([]byte(out), &j); err != nil || j["inbox"] != "missing" {
		t.Fatalf("%v %q", err, out)
	}
	// a whole endpoint still shows its waiting line
	if out, _, _ := ctlRun(t, f.e, "endpoint", "show", "o.g.bob"); !strings.Contains(out, "waiting:") || strings.Contains(out, "inbox:") {
		t.Errorf("bob: %q", out)
	}
	out, _, _ = ctlRun(t, f.e, "endpoint", "show", "o.g.bob", "--json")
	j = nil
	if err := json.Unmarshal([]byte(out), &j); err != nil || j == nil || j["inbox"] != nil {
		t.Errorf("bob json: %v %q", err, out)
	}
}

func TestNoInboxVerbs(t *testing.T) {
	f := noInboxFixture(t)
	for _, args := range [][]string{{"endpoint", "inbox", "o.g.alice"}, {"endpoint", "suspend", "o.g.alice"}, {"endpoint", "resume", "o.g.alice"}} {
		out, errb, code := ctlRun(t, f.e, args...)
		if code != 1 || out != "" || errb != "error: o.g.alice has no inbox\nhint: mashctl doctor\n" {
			t.Errorf("%v: %d %q %q", args, code, out, errb)
		}
		fits80(t, args[1], errb)
		noOldInboxWords(t, args[1], errb)
		out, errb, code = ctlRun(t, f.e, append(args, "--json")...)
		all := out + errb
		if code != 1 || !strings.Contains(all, "o.g.alice has no inbox") || !strings.Contains(all, "mashctl doctor") {
			t.Errorf("%v --json: %d %q %q", args, code, out, errb)
		}
		noOldInboxWords(t, args[1]+" --json", all)
	}
}

// A missing record reads the same in every verb that reads or changes an inbox.
func TestNoEndpointReadsTheSameEverywhere(t *testing.T) {
	f := noInboxFixture(t)
	for _, verb := range []string{"show", "inbox", "suspend", "resume", "delete"} {
		args := []string{"endpoint", verb, "o.g.zed"}
		if verb == "delete" {
			args = append(args, "--yes")
		}
		out, errb, code := ctlRun(t, f.e, args...)
		if code != 1 || out != "" || errb != "error: no endpoint o.g.zed\nhint: mashctl endpoint list\n" {
			t.Errorf("%s: %d %q %q", verb, code, out, errb)
		}
	}
}

func TestNoInboxDeleteDryRun(t *testing.T) {
	f := noInboxFixture(t)
	out, errb, code := ctlRun(t, f.e, "endpoint", "delete", "o.g.alice", "--yes", "--dry-run")
	if code != 0 || errb != "" || out != "Would delete endpoint o.g.alice (its inbox is already missing)\n" {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	fits80(t, "delete", out)
	if strings.Contains(out, "empty inbox") {
		t.Errorf("old wording: %q", out)
	}
	// a whole inbox keeps the wording it had
	out, _, _ = ctlRun(t, f.e, "endpoint", "delete", "o.g.bob", "--yes", "--dry-run")
	if out != "Would delete endpoint o.g.bob and its empty inbox\n" {
		t.Errorf("bob: %q", out)
	}
}
