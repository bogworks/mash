package main

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/endpoint"
)

// While serve's record says the stored-mail scan was skipped (the state directory was not writable), mash status --detail
// and mash doctor at a shell show it; once a later start records none, they do not. The record is written directly: a
// chmod does not block a root test.
func TestStatusDoctorShowASkippedStoredMailScan(t *testing.T) {
	w := newWorld(t, "a", "b")
	sp := spoolFor(w, "a")
	if err := os.MkdirAll(sp.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	put := func(skipped string) {
		b, _ := json.Marshal(endpoint.HookRecord{Since: time.Now().Add(-time.Hour), Host: host, PID: strconv.Itoa(os.Getpid()), At: time.Now(), ScanSkipped: skipped})
		if err := sp.NoteHookState(b); err != nil {
			t.Fatal(err)
		}
	}
	storedMail := func() json.RawMessage {
		out, _ := w.cli(t, "a", "status", "--detail", "--json")
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &m); err != nil {
			t.Fatalf("%q: %v", out, err)
		}
		got, ok := m["stored_mail"]
		if !ok {
			t.Fatalf("no stored_mail field: %s", out)
		}
		return got
	}
	if got := string(storedMail()); got != "null" {
		t.Fatalf("no record: %s", got)
	}
	put("")
	if got := string(storedMail()); got != "null" {
		t.Fatalf("scan not skipped: %s", got)
	}
	put("/no/such/state")
	var sm struct {
		Checked bool
		Dir     string
		Reason  string
	}
	if err := json.Unmarshal(storedMail(), &sm); err != nil || sm.Checked || sm.Dir != "/no/such/state" || sm.Reason != "state directory not writable" {
		t.Errorf("skipped: %+v %v", sm, err)
	}
	if out, _ := w.cli(t, "a", "status", "--detail"); !strings.Contains(out, "stored mail:    not checked: /no/such/state is not writable") {
		t.Errorf("status --detail:\n%s", out)
	}
	if out, _ := w.cli(t, "a", "doctor"); !strings.Contains(out, "stored mail  skip  not checked: /no/such/state is not writable") {
		t.Errorf("doctor:\n%s", out)
	}
	put("") // a later start that could write scanned
	if out, _ := w.cli(t, "a", "doctor"); strings.Contains(out, "stored mail") {
		t.Errorf("doctor after the scan:\n%s", out)
	}
}
