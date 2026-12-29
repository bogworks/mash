package record

import "testing"

func TestStandardProfile(t *testing.T) {
	t.Parallel()
	p := Standard()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	for ph, want := range map[Phase]int{E2E001: 2000, E2E002: 20, E2E003: 80, E2E004: 50, E2E005: 300, E2E006: 0} {
		if got := p.Mails(ph); got != want {
			t.Errorf("%s: %d mails, want %d", ph, got, want)
		}
	}
	if p.TotalMails() != 2450 || p.HotMails != 150 {
		t.Errorf("total %d, hot %d", p.TotalMails(), p.HotMails)
	}
	for _, bad := range []func(*Profile){
		func(p *Profile) { p.Machines = 0 },
		func(p *Profile) { p.Endpoints = 2 },
		func(p *Profile) { p.CutMails = -1 },
		func(p *Profile) { p.HotMails = p.FlowMails + 1 },
		func(p *Profile) { p.WakeSessions = p.Endpoints + 1 },
	} {
		q := Standard()
		bad(&q)
		if q.Validate() == nil {
			t.Errorf("%+v passed", q)
		}
	}
}

func TestEndpoints(t *testing.T) {
	t.Parallel()
	for _, n := range []int{100, 500} {
		p := Standard()
		p.Endpoints = n
		es := Endpoints(p)
		seen, per := map[string]bool{}, map[int]int{}
		for _, e := range es {
			seen[e.Address] = true
			per[e.Machine]++
		}
		if len(es) != n || len(seen) != n || len(per) != 3 || per[1]-per[3] > 1 {
			t.Errorf("%d: %d endpoints, %d addresses, per machine %v", n, len(es), len(seen), per)
		}
	}
	es := Endpoints(Standard())
	if es[0] != (Endpoint{"alice.g1.n001", 1}) || es[40] != (Endpoint{"alice.g2.n041", 2}) || es[99] != (Endpoint{"alice.g1.n100", 3}) {
		t.Errorf("%v %v %v", es[0], es[40], es[99])
	}
}

func TestMarkAndHash(t *testing.T) {
	t.Parallel()
	if m := Mark(17); m != "scalemark-000017" || FindMark("hello "+m+" there") != m || FindMark("none") != "" {
		t.Errorf("mark %q", m)
	}
	if m := Mark(1234567); FindMark(m) != m {
		t.Errorf("long mark cut: %q", FindMark(m))
	}
	if got := BodySHA256("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Errorf("hash %s", got)
	}
}
