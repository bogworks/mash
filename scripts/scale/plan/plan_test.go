package plan

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"testing"
	"time"
)

var sizes = []struct{ endpoints, machines int }{{100, 3}, {500, 3}, {20, 3}, {100, 5}}

func made(t *testing.T, endpoints, machines int) (Plan, map[string]int) {
	t.Helper()
	p, err := New(endpoints, machines)
	if err != nil {
		t.Fatal(err)
	}
	machine := map[string]int{}
	for _, e := range p.Endpoints {
		machine[e.Name] = e.Machine
	}
	return p, machine
}

func in(p Plan, phase Phase) []Send {
	var out []Send
	for _, s := range p.Sends {
		if s.Phase == phase {
			out = append(out, s)
		}
	}
	return out
}

func TestCountsPerPhase(t *testing.T) {
	want := map[Phase]struct{ accepted, refused int }{
		Flow: {2000, 0}, Wake: {20, 0}, Cut: {80, 0}, Outage: {50, 10}, Catchup: {300, 0},
	}
	for _, size := range sizes {
		p, _ := made(t, size.endpoints, size.machines)
		total := 0
		for phase, w := range want {
			accepted, refused := 0, 0
			for _, s := range in(p, phase) {
				if s.Accepted {
					accepted++
				} else {
					refused++
				}
			}
			total += accepted
			if accepted != w.accepted || refused != w.refused {
				t.Errorf("%v %s: %d accepted, %d refused; want %d, %d", size, phase, accepted, refused, w.accepted, w.refused)
			}
		}
		if total != 2450 || len(p.Sends) != 2460 {
			t.Errorf("%v: %d accepted of %d sends, want 2450 of 2460", size, total, len(p.Sends))
		}
	}
}

func TestEndpoints(t *testing.T) {
	name := regexp.MustCompile(`^alice\.g[123]\.n\d{3}$`)
	for _, size := range sizes {
		p, machine := made(t, size.endpoints, size.machines)
		if len(p.Endpoints) != size.endpoints || len(machine) != size.endpoints {
			t.Fatalf("%v: %d endpoints, %d names", size, len(p.Endpoints), len(machine))
		}
		on := map[int]int{}
		for _, e := range p.Endpoints {
			if !name.MatchString(e.Name) {
				t.Errorf("%v: name %q", size, e.Name)
			}
			on[e.Machine]++
		}
		if len(on) != size.machines {
			t.Errorf("%v: %d machines used", size, len(on))
		}
		for m, n := range on {
			if m < 1 || m > size.machines || n < size.endpoints/size.machines || n > size.endpoints/size.machines+1 {
				t.Errorf("%v: machine %d has %d endpoints", size, m, n)
			}
		}
		if size.endpoints == 100 && size.machines == 3 && on[p.CutMachine] != 33 {
			t.Errorf("the cut machine has %d endpoints, want 33", on[p.CutMachine])
		}
	}
}

func TestSends(t *testing.T) {
	for _, size := range sizes {
		p, machine := made(t, size.endpoints, size.machines)
		marks, seq := map[string]bool{}, map[string]int{}
		last := map[Phase]time.Duration{}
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
		for _, s := range in(p, Flow) {
			if s.To == p.Mailbox {
				toMailbox++
			}
			if machine[s.From] != machine[s.To] {
				between++
			}
			if s.Kind != KindTask || s.At >= 10*time.Minute {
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
	got := map[string][]string{}
	for _, s := range in(p, Wake) {
		got[s.To] = append(got[s.To], s.Kind)
		if slices.Contains(p.Idle, s.From) {
			t.Errorf("%s: sent by an idle session", s.Mark)
		}
	}
	if len(p.Idle) != 10 || len(got) != 10 {
		t.Fatalf("%d idle, %d receivers", len(p.Idle), len(got))
	}
	for _, to := range p.Idle {
		if !slices.Equal(got[to], []string{KindTask, KindFYI}) {
			t.Errorf("%s gets %v", to, got[to])
		}
	}
}

func TestCut(t *testing.T) {
	for _, size := range sizes {
		p, machine := made(t, size.endpoints, size.machines)
		among, toCut, betweenUp := 0, 0, 0
		for _, s := range in(p, Cut) {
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
	p, _ := made(t, 100, 3)
	for _, s := range in(p, Outage) {
		down := s.At >= StopAt && s.At < StopAt+StopFor
		if down == s.Accepted {
			t.Errorf("%s at %s: accepted %v", s.Mark, s.At, s.Accepted)
		}
	}
}

func TestCatchup(t *testing.T) {
	for _, size := range sizes {
		p, _ := made(t, size.endpoints, size.machines)
		n := 0
		for _, s := range in(p, Catchup) {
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

func TestBody(t *testing.T) {
	seen := map[string]bool{}
	for i := range 3 {
		mark := fmt.Sprintf("scale-%05d", i)
		seen[BodyHash(mark)] = true
		if len(BodyHash(mark)) != 64 {
			t.Errorf("hash of %s: %q", mark, BodyHash(mark))
		}
	}
	if len(seen) != 3 {
		t.Errorf("%d hashes for 3 marks", len(seen))
	}
}

func TestTooSmall(t *testing.T) {
	for _, size := range [][2]int{{100, 2}, {19, 3}, {30, 16}} {
		if _, err := New(size[0], size[1]); err == nil {
			t.Errorf("%v: no error", size)
		}
	}
}
