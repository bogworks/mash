package main

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/config"
)

// proofStub replaces revokeUsers with one that writes the given lines, as revokeUserKeys does after its count.
func proofStub(t *testing.T, lines ...string) {
	t.Helper()
	prev := revokeUsers
	revokeUsers = func(_ context.Context, _ config.Config, _ func(string) string, _ int, _ []string, out io.Writer, _ func() time.Time) (int, error) {
		for _, l := range lines {
			io.WriteString(out, l+"\n")
		}
		return fakeAcked, nil
	}
	t.Cleanup(func() { revokeUsers = prev })
	fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
}

const (
	proofApplied = "proved by applied record: nats-1, nats-2"
	proofStored  = "proved by stored record: nats-3"
)

func TestDeleteShowsProofLines(t *testing.T) {
	h := newFleetEnv(t)
	h.seed(ad("p"))
	noTerminal(t)
	proofStub(t, "revoked user key UAAAAAAA...: 3 server(s) acknowledged", proofApplied, proofStored)
	out, errb, code := h.run("endpoint", "delete", "o.g.p", "--yes")
	if code != 0 || errb != "" || !strings.HasPrefix(out, "Deleted endpoint o.g.p\n"+proofApplied+"\n"+proofStored+"\n") {
		t.Fatalf("%d %q %q", code, out, errb)
	}

	h.seed(ad("q"))
	proofStub(t, proofApplied, proofStored)
	out, _, code = h.run("endpoint", "delete", "o.g.q", "--yes", "--json")
	var doc map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &doc) != nil {
		t.Fatalf("%d %q", code, out)
	}
	if a, _ := doc["proved_by_applied_record"].([]any); len(a) != 2 || a[0] != "nats-1" || a[1] != "nats-2" {
		t.Errorf("applied: %v", doc)
	}
	if s, _ := doc["proved_by_stored_record"].([]any); len(s) != 1 || s[0] != "nats-3" {
		t.Errorf("stored: %v", doc)
	}
}

func TestDeleteWithoutProofLinesPrintsNothingExtra(t *testing.T) {
	h := newFleetEnv(t)
	h.seed(ad("p"))
	noTerminal(t)
	proofStub(t, "revoked user key UAAAAAAA...: 3 server(s) acknowledged")
	out, _, code := h.run("endpoint", "delete", "o.g.p", "--yes", "--json")
	var doc map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &doc) != nil || !sameKeys(doc, []string{"address", "deleted", "messages_deleted", "dry_run"}) {
		t.Fatalf("%d %q", code, out)
	}
}

func TestDeleteFoldsLongProofLine(t *testing.T) {
	names := make([]string, 12)
	for i := range names {
		names[i] = "nats-server-" + string(rune('a'+i))
	}
	got := proofLine("proved by applied record", strings.Join(names, ", "))
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) < 3 || lines[0] != "proved by applied record:" {
		t.Fatalf("%q", got)
	}
	for _, l := range lines {
		if len(l) > 80 {
			t.Errorf("long line %q", l)
		}
	}
	if strings.Count(got, "nats-server-") != 12 {
		t.Errorf("lost names: %q", got)
	}
}

func TestReissueShowsProofLines(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a := ad("rp")
	if _, se, code := h.run("endpoint", "create", a.String()); code != 0 {
		t.Fatalf("create: %q", se)
	}
	proofStub(t, proofApplied, proofStored)
	out, se, code := h.run("endpoint", "reissue", a.String())
	want := "Reissued credentials for " + a.String() + "\n" +
		"proved by applied record: nats-1, nats-2\nproved by stored record:  nats-3\n"
	if code != 0 || out != want {
		t.Fatalf("%d %q %q", code, out, se)
	}
	out, _, code = h.run("endpoint", "reissue", a.String(), "--json")
	var doc map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &doc) != nil {
		t.Fatalf("%d %q", code, out)
	}
	if x, _ := doc["proved_by_applied_record"].([]any); len(x) != 2 {
		t.Errorf("applied: %v", doc)
	}
	if x, _ := doc["proved_by_stored_record"].([]any); len(x) != 1 || x[0] != "nats-3" {
		t.Errorf("stored: %v", doc)
	}
}

func TestReissueWithoutProofLinesPrintsNothingExtra(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a := ad("rq")
	if _, se, code := h.run("endpoint", "create", a.String()); code != 0 {
		t.Fatalf("create: %q", se)
	}
	proofStub(t, "revoked user key UAAAAAAA...: 3 server(s) acknowledged")
	out, _, code := h.run("endpoint", "reissue", a.String())
	if code != 0 || out != "Reissued credentials for "+a.String()+"\n" {
		t.Fatalf("%d %q", code, out)
	}
	out, _, code = h.run("endpoint", "reissue", a.String(), "--json")
	var doc map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &doc) != nil || !sameKeys(doc, []string{"address", "join_file", "dry_run"}) {
		t.Fatalf("%d %q", code, out)
	}
}
