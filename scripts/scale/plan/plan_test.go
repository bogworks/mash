package plan

import (
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
)

var sizes = []struct{ endpoints, machines int }{{100, 3}, {500, 3}, {20, 3}, {100, 5}}

func profile(endpoints, machines int) record.Profile {
	p := record.Standard()
	p.Endpoints, p.Machines = endpoints, machines
	return p
}

func made(t *testing.T, endpoints, machines int) (Plan, map[string]int) {
	t.Helper()
	p, err := New(profile(endpoints, machines))
	if err != nil {
		t.Fatal(err)
	}
	machine := map[string]int{}
	for _, e := range p.Endpoints {
		machine[e.Address] = e.Machine
	}
	return p, machine
}

func in(p Plan, phase record.Phase) []Send {
	var out []Send
	for _, s := range p.Sends {
		if s.Phase == phase {
			out = append(out, s)
		}
	}
	return out
}

func TestCountsPerPhase(t *testing.T) {
	for _, size := range sizes {
		p, _ := made(t, size.endpoints, size.machines)
		refused := 0
		for _, phase := range record.Phases() {
			accepted := 0
			for _, s := range in(p, phase) {
				if !s.ExpectRefused {
					accepted++
				} else if phase == record.E2E004 {
					refused++
				} else {
					t.Errorf("%v %s: %s refused", size, phase, s.Mark)
				}
			}
			if want := p.Profile.Mails(phase); accepted != want {
				t.Errorf("%v %s: %d accepted, want %d", size, phase, accepted, want)
			}
		}
		if refused != 10 || len(p.Sends) != p.Profile.TotalMails()+10 {
			t.Errorf("%v: %d refused of %d sends", size, refused, len(p.Sends))
		}
	}
}

func TestEndpoints(t *testing.T) {
	for _, size := range sizes {
		p, _ := made(t, size.endpoints, size.machines)
		if !reflect.DeepEqual(p.Endpoints, record.Endpoints(p.Profile)) {
			t.Errorf("%v: not the endpoints of the record package", size)
		}
	}
}

func TestSends(t *testing.T) {
	for _, size := range sizes {
		p, machine := made(t, size.endpoints, size.machines)
		marks, seq := map[string]bool{}, map[string]int{}
		last := map[record.Phase]time.Duration{}
		for _, s := range p.Sends {
			if marks[s.Mark] {
				t.Fatalf("%v: mark %s twice", size, s.Mark)
			}
			marks[s.Mark] = true
			pair := s.From + " " + s.To
			seq[pair]++
			if s.Seq != seq[pair] {
				t.Errorf("%v: %s: seq %d, want %d", size, s.Mark, s.Seq, seq[pair])
			}
			if s.At < last[s.Phase] {
				t.Errorf("%v: %s: out of time order", size, s.Mark)
			}
			last[s.Phase] = s.At
			if machine[s.From] == 0 || machine[s.To] == 0 || s.From == s.To {
				t.Errorf("%v: %s: from %q to %q", size, s.Mark, s.From, s.To)
			}
		}
	}
}

func TestFlow(t *testing.T) {
	for _, size := range sizes {
		p, machine := made(t, size.endpoints, size.machines)
		toMailbox, between := 0, 0
		for _, s := range in(p, record.E2E001) {
			if s.To == p.Mailbox {
				toMailbox++
			}
			if machine[s.From] != machine[s.To] {
				between++
			}
			if s.Kind != record.Task || s.At >= 10*time.Minute {
				t.Errorf("%v: %s: %s at %s", size, s.Mark, s.Kind, s.At)
			}
		}
		if toMailbox != 150 || between < 1000 {
			t.Errorf("%v: %d to the mailbox, %d between machines", size, toMailbox, between)
		}
	}
}

func TestWake(t *testing.T) {
	p, _ := made(t, 100, 3)
	got := map[string][]record.Kind{}
	for _, s := range in(p, record.E2E002) {
		got[s.To] = append(got[s.To], s.Kind)
		if slices.Contains(p.Idle, s.From) {
			t.Errorf("%s: sent by an idle session", s.Mark)
		}
	}
	if len(p.Idle) != 10 || len(got) != 10 {
		t.Fatalf("%d idle, %d receivers", len(p.Idle), len(got))
	}
	for _, to := range p.Idle {
		if !slices.Equal(got[to], []record.Kind{record.Task, record.FYI}) {
			t.Errorf("%s gets %v", to, got[to])
		}
	}
}

func TestCut(t *testing.T) {
	for _, size := range sizes {
		p, machine := made(t, size.endpoints, size.machines)
		among, toCut, betweenUp := 0, 0, 0
		for _, s := range in(p, record.E2E003) {
			if machine[s.From] == p.CutMachine || s.At >= CutFor {
				t.Errorf("%v: %s: from the cut machine or after the cut", size, s.Mark)
			}
			if machine[s.To] == p.CutMachine {
				toCut++
				continue
			}
			among++
			if machine[s.From] != machine[s.To] {
				betweenUp++
			}
		}
		if among != 40 || toCut != 40 || betweenUp == 0 {
			t.Errorf("%v: %d among the others (%d between machines), %d to the cut machine", size, among, betweenUp, toCut)
		}
	}
}

func TestOutage(t *testing.T) {
	odd := []struct{ endpoints, machines int }{{21, 3}, {39, 3}, {41, 3}}
	for _, size := range append(slices.Clone(sizes), odd...) {
		p, _ := made(t, size.endpoints, size.machines)
		senders, receivers, waiting := map[string]bool{}, map[string]bool{}, 0
		for _, s := range in(p, record.E2E004) {
			down := s.At >= StopAt && s.At < StopAt+StopFor
			if down != s.ExpectRefused {
				t.Errorf("%v: %s at %s: refused %v", size, s.Mark, s.At, s.ExpectRefused)
			}
			want := record.Task
			if s.At < StopAt {
				want = record.FYI
				senders[s.From], receivers[s.To] = true, true
				waiting++
			}
			if s.Kind != want {
				t.Errorf("%v: %s at %s: %s, want %s", size, s.Mark, s.At, s.Kind, want)
			}
		}
		if waiting != 20 || len(receivers) != min(20, size.endpoints/2) {
			t.Errorf("%v: %d waiting for %d endpoints", size, waiting, len(receivers))
		}
		for a := range receivers {
			if senders[a] {
				t.Errorf("%v: %s waits for mail and sends before the stop", size, a)
			}
		}
	}
}

func TestCatchup(t *testing.T) {
	for _, size := range sizes {
		p, _ := made(t, size.endpoints, size.machines)
		n := 0
		for _, s := range in(p, record.E2E005) {
			if s.To != p.Off || s.From == p.Off {
				t.Errorf("%v: %s: from %s to %s", size, s.Mark, s.From, s.To)
			}
			n++
		}
		if n != 300 || p.Off == p.Mailbox || slices.Contains(p.Idle, p.Off) {
			t.Errorf("%v: %d to %s", size, n, p.Off)
		}
	}
}

func TestSamePlanEveryTime(t *testing.T) {
	for _, size := range sizes {
		a, _ := made(t, size.endpoints, size.machines)
		b, _ := made(t, size.endpoints, size.machines)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%v: two plans differ", size)
		}
	}
}

func TestMarks(t *testing.T) {
	p, _ := made(t, 100, 3)
	for i, s := range p.Sends {
		if s.Mark != record.Mark(i+1) || record.FindMark(Body(s.Mark)) != s.Mark {
			t.Fatalf("send %d: mark %q", i, s.Mark)
		}
	}
}

func TestWrite(t *testing.T) {
	p, _ := made(t, 100, 3)
	path := filepath.Join(t.TempDir(), "plan.jsonl")
	w, err := record.OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Write(w); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	events, err := record.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != len(p.Sends) {
		t.Fatalf("%d events for %d sends", len(events), len(p.Sends))
	}
	for i, e := range events {
		if e.Planned == nil || *e.Planned != p.Sends[i].Send {
			t.Fatalf("event %d is not send %d", i, i)
		}
	}
}

func TestBadProfile(t *testing.T) {
	other := record.Standard()
	other.FlowMails = 100
	for _, p := range []record.Profile{profile(100, 2), profile(19, 3), profile(30, 16), other} {
		if _, err := New(p); err == nil {
			t.Errorf("%v: no error", p)
		}
	}
}
