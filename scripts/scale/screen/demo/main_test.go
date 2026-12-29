package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
)

const (
	one = "alice.g1.n001"
	two = "alice.g2.n002"
)

// ledger is two mails of the flow and one of the cut, which arrives after the restore.
func ledger(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "small.jsonl")
	w, err := record.OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	add := func(seconds int, e record.Event) {
		e.Time = t0.Add(time.Duration(seconds) * time.Second)
		if err := w.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	sum := record.BodySHA256("x")
	plan := func(n int, ph record.Phase) {
		add(-60, record.Event{Planned: &record.Send{Mark: record.Mark(n), From: one, To: two, Phase: ph,
			Kind: record.Task, Seq: n}})
	}
	send := func(at, n int) {
		add(at, record.Event{Sent: &record.Attempt{Mark: record.Mark(n), From: one, To: two, Accepted: true,
			BodySHA256: sum}})
	}
	arrive := func(at, n int) {
		add(at, record.Event{Arrival: &record.Arrival{Receiver: two, Sender: one, Mark: record.Mark(n),
			BodySHA256: sum, Order: n, How: record.ByHook, Kind: record.Task}})
	}
	plan(1, record.E2E001)
	plan(2, record.E2E001)
	plan(3, record.E2E003)
	up := map[string]record.State{one: record.Online, two: record.Online}
	add(0, record.Event{Who: &record.Who{Moment: record.AllUp, Listed: up, Expected: up}})
	send(5, 1)
	send(6, 2)
	arrive(7, 1)
	arrive(25, 2)
	add(70, record.Event{Fault: &record.Fault{Action: record.NetworkCut, Machine: 3}})
	send(80, 3)
	add(95, record.Event{Fault: &record.Fault{Action: record.EndpointStop, Endpoint: two}})
	add(100, record.Event{Fault: &record.Fault{Action: record.EndpointStart, Endpoint: two}})
	add(250, record.Event{Fault: &record.Fault{Action: record.NetworkRestore, Machine: 3}})
	arrive(260, 3)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func demo(args ...string) (code int, stdout, stderr string, slept []time.Duration) {
	var out, errOut bytes.Buffer
	code = run(args, &out, &errOut, false, func(d time.Duration) { slept = append(slept, d) })
	return code, out.String(), errOut.String(), slept
}

func contains(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("no %q in:\n%s", w, text)
		}
	}
}

func TestReplay(t *testing.T) {
	code, stdout, stderr, slept := demo("-every", "1m", ledger(t))
	if code != 1 && code != 4 {
		t.Errorf("exit %d", code)
	}
	if !strings.HasPrefix(stderr, "Demo: replaying small.jsonl. Nothing is running.\nCommit 3f2a91c. ") {
		t.Errorf("stderr:\n%s", stderr)
	}
	contains(t, stderr, `
 01:00    2/100        2        2        0  -
 01:10    2/100        2        2        0  machine 3 cut off (0:00 of 3:00)
 01:35    2/100        3        2        1  alice.g2.n002 off
 01:40    2/100        3        2        1  machine 3 cut off (0:30 of 3:00)
 02:00    2/100        3        2        1  machine 3 cut off (0:50 of 3:00)
 03:00    2/100        3        2        1  machine 3 cut off (1:50 of 3:00)
 04:00    2/100        3        2        1  machine 3 cut off (2:50 of 3:00)
 04:10    2/100        3        2        1  -

`)
	contains(t, stdout, "Containers removed.\nRecord: scale-3f2a91c.json\nRESULT: COULD NOT DECIDE", "in 04:20.\n")
	// One second of waiting for one minute of the run.
	want := []time.Duration{time.Second, time.Second / 6}
	if len(slept) != 8 || !slices.Equal(slept[:2], want) {
		t.Errorf("slept %v", slept)
	}
	if _, _, _, slept := demo("-speed", "0", ledger(t)); slept != nil {
		t.Errorf("slept with -speed 0: %v", slept)
	}
}

func TestStopAt(t *testing.T) {
	code, stdout, stderr, _ := demo("-speed", "0", "-every", "1m", "-stop-at", "2m", ledger(t))
	if code != 4 && code != 1 {
		t.Errorf("exit %d", code)
	}
	contains(t, stderr, " 02:00    2/100        3        2        1  machine 3 cut off (0:50 of 3:00)\n\n"+
		"error: stopped at 02:00. See scale-3f2a91c.log\n")
	if strings.Contains(stderr, " 03:00 ") || strings.Contains(stdout, "Record:") {
		t.Errorf("after the stop:\n%s%s", stderr, stdout)
	}
	contains(t, stdout, "in 02:00.\n")
}

func TestFinishedBy(t *testing.T) {
	all, err := record.Read(ledger(t))
	if err != nil {
		t.Fatal(err)
	}
	planned, happened := all[:3], all[3:]
	start := happened[0].Time
	for _, tt := range []struct {
		stop int
		want []record.Phase
	}{
		{20, nil}, // mail 2 has not arrived, no later phase has begun
		{30, nil}, // no later phase has begun
		{90, []record.Phase{record.E2E001, record.E2E002}}, // E2E-002 has no mail here
		{300, []record.Phase{record.E2E001, record.E2E002}},
	} {
		if got := finishedBy(planned, happened, start.Add(time.Duration(tt.stop)*time.Second)); !slices.Equal(got, tt.want) {
			t.Errorf("at %d s: %v, want %v", tt.stop, got, tt.want)
		}
	}
	// Mail 2 never arrives: its phase is not through, whatever has begun.
	lost := slices.DeleteFunc(slices.Clone(happened), func(e record.Event) bool {
		return e.Arrival != nil && e.Arrival.Mark == record.Mark(2)
	})
	if got := finishedBy(planned, lost, start.Add(90*time.Second)); !slices.Equal(got, []record.Phase{record.E2E002}) {
		t.Errorf("with a lost mail: %v", got)
	}
}

func TestErrors(t *testing.T) {
	torn := filepath.Join(t.TempDir(), "torn.jsonl")
	if err := os.WriteFile(torn, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		nil, {"-every", "0s", torn}, {"-speed", "-1", torn}, {"-stop-at", "-1s", torn}, {"-nope", torn}, {"-h"},
		{torn}, {filepath.Join(t.TempDir(), "none.jsonl")},
	} {
		code, stdout, stderr, _ := demo(args...)
		if code != 2 || stdout != "" || !strings.HasPrefix(stderr, "error: ") || strings.Count(stderr, "\n") != 1 {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, stdout, stderr)
		}
	}
}

func TestNobodyIsOnlineWithoutTheServer(t *testing.T) {
	st := &state{online: 2}
	st.take(record.Event{Fault: &record.Fault{Action: record.ServerStop}})
	if p := st.progress(time.Time{}, 0); p.Online != 0 || p.Broken != "server stopped" {
		t.Errorf("%+v", p)
	}
	up := map[string]record.State{one: record.Online, two: record.Offline}
	st.take(record.Event{Fault: &record.Fault{Action: record.ServerStart}})
	st.take(record.Event{Who: &record.Who{Listed: up}})
	if p := st.progress(time.Time{}, 0); p.Online != 1 || p.Broken != "" {
		t.Errorf("%+v", p)
	}
}
