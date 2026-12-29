package main

import (
	"bytes"
	"context"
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
		add(at, record.Event{Sent: &record.Attempt{Mark: record.Mark(n), From: one, To: two, Outcome: record.Accepted,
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
	code = run(context.Background(), args, &out, &errOut, false,
		func(_ context.Context, d time.Duration) { slept = append(slept, d) })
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
	if code != 1 && code != 5 {
		t.Errorf("exit %d", code)
	}
	if !strings.HasPrefix(stderr, "Demo: replaying small.jsonl. Nothing is running.\nCommit 3f2a91c. ") {
		t.Errorf("stderr:\n%s", stderr)
	}
	contains(t, stderr, "About 35 min.\n", `
01:00    2/100        2       2          0  next: waking 10 idle sessions
01:10    2/100        2       2          0  machine 3 cut off (0:00 of 3:00)
01:35    2/100        3       2          1  300 mails to a mailbox that is off
warning: 1 mail overdue at 01:40: alice.g2.n002 #3
01:40    2/100        3       2          1  checking who is online
02:00    2/100        3       2          1  checking who is online
03:00    2/100        3       2          1  checking who is online
04:00    2/100        3       2          1  checking who is online

`)
	contains(t, stdout, "DEMO RESULT: ", "in 04:20. Nothing was tested.\n")
	if strings.Contains(stdout, "Record:") {
		t.Errorf("a record in:\n%s", stdout)
	}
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
	file := ledger(t)
	code, stdout, stderr, _ := demo("-speed", "0", "-every", "1m", "-stop-at", "2m", file)
	if code != 5 && code != 1 {
		t.Errorf("exit %d", code)
	}
	contains(t, stderr, "02:00    2/100        3       2          1  checking who is online\n\n"+
		"error: machine 2 exited at 02:00 (checking who is online); run stopped. See "+filepath.Join(filepath.Dir(file), logName)+"\n")
	if strings.Contains(stderr, "\n03:00 ") {
		t.Errorf("after the stop:\n%s", stderr)
	}
	contains(t, stdout, "in 02:00. Nothing was tested.\n")
}

func TestExitCodes(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"pass", []string{passing(t, "")}, 0, "DEMO RESULT: PASS (6 pass, 0 fail, 0 not run)"},
		{"fail", []string{passing(t, record.Mark(200))}, 1, "DEMO RESULT: FAIL"},
		{"wrong usage", nil, 2, "error: usage: "},
		{"could not decide", []string{"-stop-at", "1m", passing(t, "")}, 5, "DEMO RESULT: COULD NOT DECIDE"},
	} {
		code, stdout, stderr, _ := demo(append([]string{"-speed", "0"}, tt.args...)...)
		if code != tt.code || !strings.Contains(stdout+stderr, tt.want) {
			t.Errorf("%s: exit %d:\n%s%s", tt.name, code, stderr, stdout)
		}
		if tt.code == 1 {
			contains(t, stderr, "warning: 1 mail overdue at ", "error: check failed: mail; 1 mail overdue at ", "(mail among all 100). See ")
		}
	}
}

// A cancel in the middle of a wait ends the open row and nothing more is shown.
func TestCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errOut bytes.Buffer
	waits := 0
	code := run(ctx, []string{ledger(t)}, &out, &errOut, true, func(context.Context, time.Duration) {
		if waits++; waits == 3 {
			cancel()
		}
	})
	if code != 3 || out.Len() != 0 || waits != 3 || !strings.HasSuffix(errOut.String(), "\nerror: cancelled\n") ||
		strings.HasSuffix(errOut.String(), "\n\nerror: cancelled\n") {
		t.Errorf("exit %d after %d waits, stdout %q, stderr %q", code, waits, out.String(), errOut.String())
	}
	pause(ctx, time.Hour) // returns at once
}

func TestHelp(t *testing.T) {
	for _, arg := range []string{"-h", "--help"} {
		code, stdout, stderr, _ := demo(arg)
		if code != 0 || stderr != "" || !strings.HasPrefix(stdout, usage+"\n") || !strings.HasSuffix(stdout, screen.Help) {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", arg, code, stdout, stderr)
		}
		for line := range strings.SplitSeq(stdout, "\n") {
			if len(line) > 80 {
				t.Errorf("%d columns: %q", len(line), line)
			}
		}
	}
}

// passing writes a ledger of a whole run of the standard profile that passes; the mail with the mark lost never
// arrives.
func passing(t *testing.T, lost string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "passing.jsonl")
	w, err := record.OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	add := func(sec float64, e record.Event) {
		e.Time = t0.Add(time.Duration(sec * float64(time.Second)))
		if err := w.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	p := record.Standard()
	eps := record.Endpoints(p)
	n, seq := 0, map[[2]string]int{}
	// mail plans and sends one mail; arrive < 0 is a send that is refused.
	mail := func(ph record.Phase, from, to int, kind record.Kind, sent, arrive float64) {
		n++
		mark, f, g := record.Mark(n), eps[from].Address, eps[to].Address
		seq[[2]string{f, g}]++
		add(-60, record.Event{Planned: &record.Send{Mark: mark, From: f, To: g, Phase: ph, Kind: kind,
			Seq: seq[[2]string{f, g}], ExpectRefused: arrive < 0}})
		a := record.Attempt{Mark: mark, From: f, To: g, Outcome: record.Accepted, BodySHA256: record.BodySHA256(mark)}
		if arrive < 0 {
			a.Outcome, a.Error = record.Refused, "no server"
		}
		add(sent, record.Event{Sent: &a})
		if arrive >= 0 && mark != lost {
			add(arrive, record.Event{Arrival: &record.Arrival{Receiver: g, Sender: f, Mark: mark, BodySHA256: a.BodySHA256,
				Order: n, How: record.ByHook, Kind: kind}})
		}
	}
	fault := func(sec float64, f record.Fault) { add(sec, record.Event{Fault: &f}) }
	who := func(sec float64, m record.Moment, cut bool) {
		listed := map[string]record.State{}
		for _, e := range eps {
			listed[e.Address] = record.Online
			if cut && e.Machine == 3 {
				listed[e.Address] = record.Offline
			}
		}
		add(sec, record.Event{Who: &record.Who{Moment: m, Listed: listed, Expected: listed}})
	}
	serving := func(sec float64) {
		procs := map[string]string{}
		for _, e := range eps {
			procs[e.Address] = "1@100"
		}
		add(sec, record.Event{Serving: &record.Serving{Processes: procs}})
	}

	who(-10, record.AllUp, false)
	for i := range p.FlowMails {
		from, to := i%len(eps), (i+50)%len(eps)
		if i < p.HotMails {
			from, to = 1+i%10, 0
		}
		mail(record.E2E001, from, to, record.Task, float64(i)*0.28, float64(i)*0.28+1)
	}
	for i := range p.WakeSessions {
		idle := func(sec float64) {
			add(sec, record.Event{Idle: &record.Idle{Endpoint: eps[2+i].Address, HookOn: true}})
		}
		idle(700)
		mail(record.E2E002, 20+i, 2+i, record.Task, 710, 757)
		add(756, record.Event{Wake: &record.Wake{Endpoint: eps[2+i].Address}})
		idle(760)
		mail(record.E2E002, 20+i, 2+i, record.FYI, 800, 930)
	}
	fault(1000, record.Fault{Action: record.NetworkCut, Machine: 3})
	for i := range p.CutMails / 2 {
		sent := 1010 + float64(i)
		from, to := i%30, 34+i%30
		if i%2 == 1 {
			from, to = to, from
		}
		mail(record.E2E003, from, to, record.Task, sent, sent+1)
		mail(record.E2E003, i%30, 67+i%33, record.Task, sent, 1185+float64(i)*0.1)
	}
	who(1060, record.Poll, true)
	who(1100, record.MachineCut, true)
	fault(1180, record.Fault{Action: record.NetworkRestore, Machine: 3})
	who(1200, record.Poll, false)
	serving(1400)
	for i := range 20 {
		mail(record.E2E004, i, i+1, record.Task, 1410+float64(i), 1640+float64(i)*0.1)
	}
	fault(1430, record.Fault{Action: record.ServerStop})
	for i := range 10 {
		mail(record.E2E004, 20+i, 21+i, record.Task, 1440+float64(i), -1)
	}
	fault(1620, record.Fault{Action: record.ServerStart})
	for i := range p.StopMails - 20 {
		mail(record.E2E004, 40+i, 41+i, record.Task, 1650+float64(i), 1651+float64(i))
	}
	who(1660, record.Poll, false)
	serving(1700)
	who(1750, record.ServerBack, false)
	fault(1800, record.Fault{Action: record.EndpointStop, Endpoint: eps[1].Address})
	for i := range p.WaitingMails {
		mail(record.E2E005, 12+i%10, 1, record.Task, 1810+float64(i)*0.4, 1960+float64(i)*0.1)
	}
	fault(1950, record.Fault{Action: record.EndpointStart, Endpoint: eps[1].Address})
	who(2100, record.End, false)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// Each receiver numbers its arrivals in the order of their times.
	events, err := record.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	ordered := filepath.Join(t.TempDir(), "ordered.jsonl")
	if w, err = record.OpenWriter(ordered); err != nil {
		t.Fatal(err)
	}
	order := map[string]int{}
	for _, e := range events {
		if e.Arrival != nil {
			order[e.Arrival.Receiver]++
			e.Arrival.Order = order[e.Arrival.Receiver]
		}
		if err := w.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return ordered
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
		nil, {"-every", "0s", torn}, {"-speed", "-1", torn}, {"-stop-at", "-1s", torn}, {"-nope", torn},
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
		add(sent, record.Event{Sent: &record.Attempt{Mark: record.Mark(n), From: one, To: two, Outcome: record.Accepted,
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
		if strings.HasPrefix(row, "warning: ") {
			continue
		}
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
