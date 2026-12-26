package main

import (
	"context"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/config"
)

// proofStub replaces revokeUsers with one that writes the given lines, as revokeUserKeys does after its count.
func proofStub(t *testing.T, lines ...string) {
	t.Helper()
	var applied, stored []string
	for _, l := range lines {
		if v, ok := strings.CutPrefix(l, "proved by applied record: "); ok {
			applied = strings.Split(v, ", ")
		}
		if v, ok := strings.CutPrefix(l, "proved by stored record: "); ok {
			stored = strings.Split(v, ", ")
		}
	}
	proofStubNames(t, applied, stored, lines...)
}

// proofStubNames is proofStub with the server names given as they are, as revokeUserKeys hands them to the sink.
func proofStubNames(t *testing.T, applied, stored []string, lines ...string) {
	t.Helper()
	prev := revokeUsers
	revokeUsers = func(_ context.Context, _ config.Config, _ func(string) string, _ int, _ []string, out io.Writer, _ func(string) time.Time, _ func(context.Context) error) (int, error) {
		for _, l := range lines {
			io.WriteString(out, l+"\n")
		}
		if ps, ok := out.(proofSink); ok {
			ps.SetProof(revokeProof{Applied: applied, Stored: stored})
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
	out, errb, code := h.run("endpoint", "delete", "o.g.p", "--yes", "--detail")
	if code != 0 || errb != "" || !strings.HasPrefix(out, "Deleted endpoint o.g.p\n"+proofApplied+"\n"+proofStored+"\n") {
		t.Fatalf("%d %q %q", code, out, errb)
	}

	h.seed(ad("n"))
	proofStub(t, proofApplied, proofStored)
	out, _, code = h.run("endpoint", "delete", "o.g.n", "--yes")
	if code != 0 || strings.Contains(out, "proved by") {
		t.Fatalf("without --detail: %d %q", code, out)
	}

	h.seed(ad("q"))
	proofStub(t, proofApplied, proofStored)
	out, _, code = h.run("endpoint", "delete", "o.g.q", "--yes", "--dry-run")
	if code != 0 || strings.Contains(out, "proved by") {
		t.Fatalf("dry run: %d %q", code, out)
	}
	out, _, code = h.run("endpoint", "delete", "o.g.q", "--yes", "--json")
	var doc map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &doc) != nil || !sameKeys(doc, []string{"address", "deleted", "messages_deleted", "dry_run"}) {
		t.Fatalf("json without --detail: %d %q", code, out)
	}
	h.seed(ad("r"))
	proofStub(t, proofApplied, proofStored)
	out, _, code = h.run("endpoint", "delete", "o.g.r", "--yes", "--json", "--detail")
	doc = nil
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
	got := proofLine("proved by applied record", names)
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
	if code != 0 || strings.Contains(out, "proved by") {
		t.Fatalf("without --detail: %d %q %q", code, out, se)
	}
	proofStub(t, proofApplied, proofStored)
	out, se, code = h.run("endpoint", "reissue", a.String(), "--detail")
	want := "Reissued credentials for " + a.String() + "\n" + reissueNext(a.String()) +
		"servers acknowledged:     " + strconv.Itoa(fakeAcked) + "\n" +
		"proved by applied record: nats-1, nats-2\nproved by stored record:  nats-3\n"
	if code != 0 || out != want {
		t.Fatalf("%d %q %q", code, out, se)
	}
	proofStub(t, proofApplied, proofStored)
	out, _, code = h.run("endpoint", "reissue", a.String(), "--json")
	var doc map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &doc) != nil || !sameKeys(doc, []string{"address", "join_file", "dry_run"}) {
		t.Fatalf("json without --detail: %d %q", code, out)
	}
	proofStub(t, proofApplied, proofStored)
	out, _, code = h.run("endpoint", "reissue", a.String(), "--json", "--detail", "--dry-run")
	doc = nil
	if code != 0 || json.Unmarshal([]byte(out), &doc) != nil || !sameKeys(doc, []string{"address", "join_file", "dry_run"}) {
		t.Fatalf("dry run: %d %q", code, out)
	}
	proofStub(t, proofApplied, proofStored)
	out, _, code = h.run("endpoint", "reissue", a.String(), "--json", "--detail")
	doc = nil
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
	if code != 0 || out != "Reissued credentials for "+a.String()+"\n"+reissueNext(a.String()) {
		t.Fatalf("%d %q", code, out)
	}
	out, _, code = h.run("endpoint", "reissue", a.String(), "--json")
	var doc map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &doc) != nil || !sameKeys(doc, []string{"address", "join_file", "dry_run"}) {
		t.Fatalf("%d %q", code, out)
	}
}

func TestProofJSONKeepsNamesWhole(t *testing.T) {
	applied := []string{"a,", "b (ID1)"}
	stored := []string{"c, d", "b (ID1)"}
	check := func(doc map[string]any) {
		t.Helper()
		for key, want := range map[string][]string{"proved_by_applied_record": applied, "proved_by_stored_record": stored} {
			got, _ := doc[key].([]any)
			if len(got) != len(want) {
				t.Fatalf("%s: %v", key, doc)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("%s[%d] = %v, want %q", key, i, got[i], want[i])
				}
			}
		}
	}
	h := newFleetEnv(t)
	h.seed(ad("w"))
	noTerminal(t)
	proofStubNames(t, applied, stored, "proved by applied record: a,, b (ID1)")
	out, _, code := h.run("endpoint", "delete", "o.g.w", "--yes", "--json", "--detail")
	var doc map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &doc) != nil {
		t.Fatalf("delete %d %q", code, out)
	}
	check(doc)

	fakeRevoke(t, nil)
	a := ad("rw")
	if _, se, code := h.run("endpoint", "create", a.String()); code != 0 {
		t.Fatalf("create: %q", se)
	}
	proofStubNames(t, applied, stored)
	out, _, code = h.run("endpoint", "reissue", a.String(), "--json", "--detail")
	doc = nil
	if code != 0 || json.Unmarshal([]byte(out), &doc) != nil {
		t.Fatalf("reissue %d %q", code, out)
	}
	check(doc)
}

func TestProofTextCleansNamesAndKeepsAJoinedNameWhole(t *testing.T) {
	got := proofLine("proved by applied record", []string{"a\nb", "x, y"})
	if strings.Count(got, "\n") != 1 {
		t.Fatalf("a control character reached the output: %q", got)
	}
	long := []string{strings.Repeat("n", 70) + ", m", "other-server"}
	lines := strings.Split(strings.TrimSuffix(proofLine("l", long), "\n"), "\n")
	if len(lines) != 3 || lines[1] != "  "+long[0]+"," {
		t.Fatalf("a name was split: %q", lines)
	}
}
