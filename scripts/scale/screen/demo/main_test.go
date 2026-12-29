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
	"github.com/bogworks/mash/scripts/scale/screen"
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
 01:00    2/100        2        2        0  next: waking 10 idle sessions
 01:10    2/100        2        2        0  machine 3 cut off (0:00 of 3:00)
 01:35    2/100        3        2        1  300 mails to a mailbox that is off
 01:40    2/100        3        2        1  checking who is online
 02:00    2/100        3        2        1  checking who is online
 03:00    2/100        3        2        1  checking who is online
 04:00    2/100        3        2        1  checking who is online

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
	contains(t, stderr, " 02:00    2/100        3        2        1  checking who is online\n\n"+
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

// whole writes a ledger that goes through every step: one mail a phase, all 100 online. drop leaves events out.
func whole(t *testing.T, drop func(seconds int, e record.Event) bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "whole.jsonl")
	w, err := record.OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	add := func(seconds int, e record.Event) {
		e.Time = t0.Add(time.Duration(seconds) * time.Second)
		if drop != nil && drop(seconds, e) {
			return
		}
		if err := w.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	all, cut := map[string]record.State{}, map[string]record.State{}
	for _, e := range record.Endpoints(record.Standard()) {
		all[e.Address], cut[e.Address] = record.Online, record.Online
		if e.Machine == 3 {
			cut[e.Address] = record.Offline
		}
	}
	who := func(at int, listed map[string]record.State) {
		add(at, record.Event{Who: &record.Who{Moment: record.Poll, Listed: listed, Expected: listed}})
	}
	sum := record.BodySHA256("x")
	for n, ph := range record.Phases()[:5] {
		add(-60, record.Event{Planned: &record.Send{Mark: record.Mark(n + 1), From: one, To: two, Phase: ph,
			Kind: record.Task, Seq: n + 1}})
	}
	mail := func(sent, arrived, n int) {
		add(sent, record.Event{Sent: &record.Attempt{Mark: record.Mark(n), From: one, To: two, Accepted: true,
			BodySHA256: sum}})
		add(arrived, record.Event{Arrival: &record.Arrival{Receiver: two, Sender: one, Mark: record.Mark(n),
			BodySHA256: sum, Order: n, How: record.ByHook, Kind: record.Task}})
	}
	fault := func(at int, f record.Fault) { add(at, record.Event{Fault: &f}) }
	who(0, all)
	mail(5, 7, 1)
	add(20, record.Event{Idle: &record.Idle{Endpoint: two, HookOn: true}})
	mail(25, 35, 2)
	fault(70, record.Fault{Action: record.NetworkCut, Machine: 3})
	who(75, cut)
	mail(80, 260, 3)
	fault(250, record.Fault{Action: record.NetworkRestore, Machine: 3})
	who(270, all)
	fault(300, record.Fault{Action: record.ServerStop})
	fault(400, record.Fault{Action: record.ServerStart})
	mail(405, 410, 4)
	who(420, all)
	fault(450, record.Fault{Action: record.EndpointStop, Endpoint: two})
	mail(455, 510, 5)
	fault(500, record.Fault{Action: record.EndpointStart, Endpoint: two})
	who(540, all)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// steps replays a ledger and gives what the last column says, without its times and without repeats.
func steps(t *testing.T, path string) (out []string) {
	t.Helper()
	_, _, stderr, _ := demo("-speed", "0", "-every", "5s", path)
	_, rows, _ := strings.Cut(stderr, "  now\n")
	rows, _, _ = strings.Cut(rows, "\n\n")
	for row := range strings.SplitSeq(rows, "\n") {
		words, _, _ := strings.Cut(row[44:], " (")
		if len(out) == 0 || out[len(out)-1] != words {
			out = append(out, words)
		}
	}
	return out
}

var inOrder = []string{
	"mail among all 100", "next: waking 10 idle sessions", "waking 10 idle sessions", "next: cutting off machine 3",
	"machine 3 cut off", "machine 3 back, waiting for it", "next: stopping the server", "server stopped",
	"server back, waiting for all 100", "next: a mailbox that is off", "300 mails to a mailbox that is off",
	"mailbox back, taking its 300 mails", "checking who is online",
}

func TestSteps(t *testing.T) {
	if got := steps(t, whole(t, nil)); !slices.Equal(got, inOrder) {
		t.Errorf("got %q", got)
	}
}

// Whatever mail or answer of who is missing, the steps stay in order and reach the last one.
func TestStepsWithSomethingMissing(t *testing.T) {
	check := func(name string, got []string) {
		t.Helper()
		last := -1
		for _, words := range got {
			i := slices.Index(inOrder, words)
			if i <= last {
				t.Errorf("%s: out of order: %q", name, got)
			}
			last = i
		}
		if last != len(inOrder)-1 {
			t.Errorf("%s: stuck: %q", name, got)
		}
	}
	for n := 1; n <= 5; n++ {
		lost := func(_ int, e record.Event) bool { return e.Arrival != nil && e.Arrival.Mark == record.Mark(n) }
		check(record.Mark(n), steps(t, whole(t, lost)))
	}
	for _, at := range []int{270, 420} {
		silent := func(seconds int, e record.Event) bool { return e.Who != nil && seconds == at }
		check("no who", steps(t, whole(t, silent)))
	}
}

func TestNobodyIsOnlineWithoutTheServer(t *testing.T) {
	st := newState(record.Standard(), nil, nil)
	st.online = 2
	st.take(record.Event{Fault: &record.Fault{Action: record.ServerStop}})
	if p := st.progress(time.Time{}, 0); p.Online != 0 || p.Now != screen.ServerStopped() || p.Of != outageFor {
		t.Errorf("%+v", p)
	}
	up := map[string]record.State{one: record.Online, two: record.Offline}
	st.take(record.Event{Fault: &record.Fault{Action: record.ServerStart}})
	st.take(record.Event{Who: &record.Who{Listed: up}})
	// An earlier event of the list does not take the step back.
	st.take(record.Event{Fault: &record.Fault{Action: record.NetworkCut, Machine: 3}})
	if p := st.progress(time.Time{}, 0); p.Online != 1 || p.Now != screen.ServerBack(100) || p.Of != 0 {
		t.Errorf("%+v", p)
	}
}
