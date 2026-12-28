package main

// Going back: after both sides are on the candidate, each reinstalls the previous release over it and restarts, on the
// same state folders and the same server. The step runs after every other check of the upgrade, so it changes none of
// their verdicts.
//
// It does not run for an upgrade that crosses the switch-on release, which the upgrade page gives as one-way. There is
// no Claude Code in the machine, so going back to the previous plugin is not checked.

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/release"
	"github.com/bogworks/mash/scripts/upgradeproof/inventory"
)

// canGoBack reports whether the proof goes back from version to prev.
func canGoBack(prev, version string) bool { return !crossesSwitchOn(prev, version) }

// heldMailWait is how long after a restart the step waits for mail the ended session still held. The server delivers it
// again only when the inbox consumer's ack wait (30 s) has run out; the rest is margin.
const heldMailWait = 90 * time.Second

// stepBack is the going-back step: Alice goes back first and works next to Bob on the candidate, then Bob and the
// administrator go back.
func (r *runner) stepBack(s *stepCtx) {
	alice, bob, admin := r.personas["alice"], r.personas["bob"], r.personas["admin"]
	for _, p := range []*persona{alice, bob} {
		ver, err := r.sessions[p.name].reportedVersion()
		if !s.need(err == nil && ver == r.cfg.version, p.name+" is on the candidate before going back", "reports %q %v", ver, err) {
			return
		}
	}
	// Mail the candidate shows, which must not be shown again.
	for _, m := range []struct {
		token    string
		from, to *persona
	}{{"g01", bob, alice}, {"g02", alice, bob}} {
		if !r.mailEntry(s, m.from, m.to, m.token, "shown by the candidate before going back "+m.token, "back", inventory.Delivered) {
			return
		}
		time.Sleep(3 * time.Second)
		s.need(r.drain(m.to) == nil, m.to.name+"'s hook runs", "")
		n := r.invOf(m.to.addr).Tally.Shown(inventory.ID{Seq: seqOf(r, m.to.addr, m.token), Sender: m.from.addr, Nonce: m.token})
		s.ok(n == 1, m.to.name+" was shown "+m.token+" once before going back", "shown %d times", n)
	}
	// How the candidate lists Alice's mail, for herself and for the administrator.
	ownBefore, ok := r.ownInbox(s, alice, "alice-mash-inbox-before-back.json")
	if !ok {
		return
	}
	admBefore, raw, err := r.adminInbox(alice.addr)
	r.evid["alice-inbox-before-back.json"] = rawOrText(raw)
	if !s.need(err == nil, "mashctl lists Alice's inbox before going back", "%v", err) {
		return
	}

	// goBack sends the waiting mail of one side: one message while the candidate session is open (it holds it, not
	// shown), one while no session is open.
	goBack := func(p, from *persona, open, closed string) bool {
		if !r.mailEntry(s, from, p, open, "waiting in the candidate session when going back "+open, "back", inventory.Pending) {
			return false
		}
		time.Sleep(3 * time.Second)
		if !r.reinstallPrevious(s, p, func() {
			r.mailEntry(s, from, p, closed, "sent while no session was open "+closed, "back", inventory.Pending)
		}) {
			return false
		}
		// The held message comes back only after the ack wait, so the hook is run until it has been shown.
		held := inventory.ID{Seq: seqOf(r, p.addr, open), Sender: from.addr, Nonce: open}
		start := time.Now()
		err := r.drain(p)
		for err == nil && r.invOf(p.addr).Tally.Shown(held) == 0 && time.Since(start) < heldMailWait {
			time.Sleep(3 * time.Second)
			err = r.drain(p)
		}
		s.ok(err == nil, p.name+"'s hook of "+r.cfg.prev+" runs", "%v", err)
		s.note("%s: the hook was run for %s after the new session had started and scanned, waiting for %s", p.name, time.Since(start).Round(time.Second), open)
		for _, token := range []string{open, closed} {
			n := r.invOf(p.addr).Tally.Shown(inventory.ID{Seq: seqOf(r, p.addr, token), Sender: from.addr, Nonce: token})
			s.ok(n == 1, p.name+": waiting mail "+token+" arrives exactly once after going back", "shown %d times", n)
		}
		return true
	}

	if !goBack(alice, bob, "k01", "k02") {
		return
	}
	s.note("mixed pair: alice is back on %s, bob is on %s", r.cfg.prev, r.cfg.version)
	r.mixed(s, alice, bob, "back-mixed", "h")
	if !goBack(bob, alice, "k03", "k04") {
		return
	}

	s.note("the administrator goes back")
	if !r.installPrevious(s, admin) {
		return
	}
	d := r.mashctl("doctor")
	s.ok(d.ok() && !strings.Contains(d.Out, notSigned), "mashctl "+r.cfg.prev+" doctor finds no problem on what the candidate wrote", "exit %d", d.Code)
	r.mixed(s, alice, bob, "back-both", "j")
	for _, p := range []*persona{alice, bob} {
		s.ok(r.drain(p) == nil, p.name+"'s hook is drained", "")
	}

	// Same compares two listings; here "before" is the candidate's and "after" is the previous release's.
	s.note("in the listing checks below, \"before the upgrade\" means on the candidate and \"after\" means gone back")
	entries := r.invOf(alice.addr).Entries
	same := func(name string, before, after []inventory.Row) {
		limit := maxSeq(before)
		var kept []inventory.Row
		for _, row := range after {
			if row.Seq <= limit {
				kept = append(kept, row)
			}
		}
		probs := inventory.Same(before, kept, entries, release.RequiresProofs(r.cfg.prev))
		s.ok(len(probs) == 0, name+": the same messages are listed, the refused ones still refused with their reasons",
			"%d refused of %d, %d before; %d problems", refusedRows(kept), len(kept), refusedRows(before), len(probs))
		for _, p := range probs {
			s.note("%s", p)
		}
	}
	if ownAfter, ok := r.ownInbox(s, alice, "alice-mash-inbox-after-back.json"); ok {
		same("mash inbox", ownBefore, ownAfter)
	}
	admAfter, raw, err := r.adminInbox(alice.addr)
	r.evid["alice-inbox-after-back.json"] = rawOrText(raw)
	if s.need(err == nil, "mashctl lists Alice's inbox after going back", "%v", err) {
		same("mashctl endpoint inbox", admBefore, admAfter)
	}
	for _, p := range []*persona{alice, bob} {
		iv := r.invOf(p.addr)
		probs := inventory.Compare(iv.Entries, iv.Tally)
		s.ok(len(inventory.Check(iv.Entries)) == 0 && len(probs) == 0,
			p.name+": after going back every message still ended exactly as expected, judged one by one", "%d messages, %d problems", len(iv.Entries), len(probs))
		for _, pr := range probs {
			s.note("%s: %s", p.name, pr)
		}
		r.evid["inventory-"+p.name+"-after-back.json"] = iv.Entries
	}
}

func refusedRows(rows []inventory.Row) int {
	n := 0
	for _, row := range rows {
		if row.Refused {
			n++
		}
	}
	return n
}

// ownInbox is p's own `mash inbox` listing as rows.
func (r *runner) ownInbox(s *stepCtx, p *persona, evidence string) ([]inventory.Row, bool) {
	res := r.mash(p, "inbox", "--json", "--limit", "100")
	r.evid[evidence] = rawOrText(res.Out)
	if !s.ok(res.ok(), "mash inbox --json for "+p.name, "exit %d", res.Code) {
		return nil, false
	}
	rows, err := rowsFrom(res.Out)
	return rows, s.need(err == nil, "read "+p.name+"'s inbox listing", "%v", err)
}

// installPrevious runs the previous release's install.sh over what p has and checks that its programs are installed.
func (r *runner) installPrevious(s *stepCtx, p *persona) bool {
	res := r.install(p, r.prevInstal, r.oldTag(), "", true)
	if !s.ok(res.ok(), p.name+": install.sh "+r.oldTag()+" over the candidate exits 0", "exit %d", res.Code) {
		return false
	}
	all := true
	for _, n := range release.Programs {
		want, listed := sumsLine(r.prevSums, n+"-"+r.goos+"-"+r.goarch)
		if !listed {
			s.note("%s: %s has no %s; the candidate's stays installed", p.name, r.oldTag(), n)
			continue
		}
		got, _ := fileSHA(p.bin(n))
		all = s.ok(got == want, p.name+": installed "+n+" is the published "+r.oldTag()+" build", "installed %s, published %s", got, want) && all
	}
	return all
}

// reinstallPrevious takes p back: install over the candidate, end the open session, start one of the previous release on
// the same state folder. whileClosed runs between the two sessions. The credentials must be the ones p already had.
func (r *runner) reinstallPrevious(s *stepCtx, p *persona, whileClosed func()) bool {
	s.note("%s goes back to %s", p.name, r.cfg.prev)
	creds := filepath.Join(p.cfg, p.addr+".creds")
	credsBefore, err := fileSHA(creds)
	if !s.need(err == nil, "read "+p.name+"'s credentials file", "%v", err) {
		return false
	}
	before := r.sessions[p.name]
	if !r.installPrevious(s, p) {
		return false
	}
	exited, status := before.stop(30 * time.Second)
	s.ok(exited && status == 0, p.name+": the candidate session ends cleanly", "exited %v status %d", exited, status)
	whileClosed()
	ss, ok := r.startSessionFor(s, p, 3)
	if !ok {
		return false
	}
	pr := r.recordProc(s, p, ss)
	if !s.ok(pr.Reported == r.cfg.prev, p.name+": a "+r.cfg.prev+" session starts on the state the candidate wrote", "reports %s", pr.Reported) {
		return false
	}
	time.Sleep(6 * time.Second) // the new session scans the stored mail before it delivers
	v := r.mash(p, "version")
	s.ok(v.ok() && strings.Contains(v.Out, r.cfg.prev), p.name+": mash version reports "+r.cfg.prev, "%s", strings.TrimSpace(v.Out))
	d := r.mash(p, "doctor")
	s.ok(d.ok() && !strings.Contains(d.Out, notSigned), p.name+": mash "+r.cfg.prev+" doctor finds no problem", "exit %d", d.Code)
	credsAfter, err := fileSHA(creds)
	s.ok(err == nil && credsAfter == credsBefore, p.name+": the same credentials file serves, nothing was reissued", "%v", err)
	return true
}
