package main

// Going back: after both sides are on the candidate, each reinstalls the previous release over it and restarts, on the
// same state folders and the same server. The step runs after every other check of the upgrade, so it changes none of
// their verdicts.
//
// It does not run for an upgrade that crosses the switch-on release, which the upgrade page gives as one-way. There is
// no Claude Code in the machine, so going back to the previous plugin is not checked.

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/release"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/scripts/upgradeproof/inventory"
)

// canGoBack reports whether the proof goes back from version to prev.
func canGoBack(prev, version string) bool { return !crossesSwitchOn(prev, version) }

// heldMailWait is how long after a restart the step waits for mail the ended session still held. The server delivers it
// again only when the inbox consumer's ack wait (30 s) has run out; the rest is margin.
const heldMailWait = 90 * time.Second

// arrivalWait is how long the run waits for a sent message to be shown.
const arrivalWait = 30 * time.Second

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
		err := r.drainUntilShown(m.to, m.from, arrivalWait, m.token)
		s.need(err == nil, m.to.name+"'s hook runs and shows "+m.token, "%v", err)
		n := r.shownTimes(m.to, m.from, m.token)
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

	// The candidate's listings against what the upgrade steps expect, the refusal reasons included: the listings made
	// after going back are compared with these.
	for _, l := range []struct {
		name string
		rows []inventory.Row
	}{{"mash inbox", ownBefore}, {"mashctl endpoint inbox", admBefore}} {
		probs := inventory.Same(r.before, rowsUpTo(l.rows, maxSeq(r.before)), r.invOf(alice.addr).Entries, release.RequiresProofs(r.cfg.prev))
		s.ok(len(probs) == 0, l.name+": on the candidate the same messages are listed as before the upgrade, the refused ones refused with their reasons",
			"%d problems", len(probs))
		for _, p := range probs {
			s.note("%s", p)
		}
	}

	// goBack sends the waiting mail of one side: one message while the candidate session is open (it holds it, not
	// shown), one while no session is open.
	goBack := func(p, from *persona, open, closed string) bool {
		if !r.mailEntry(s, from, p, open, "waiting in the candidate session when going back "+open, "back", inventory.Pending) {
			return false
		}
		err := r.awaitHeld(p, seqOf(r, p.addr, open), heldMailWait)
		if !s.need(err == nil, p.name+"'s candidate session holds "+open+": delivered to it and not acknowledged", "%v", err) {
			return false
		}
		if !r.reinstallPrevious(s, p, func() {
			r.mailEntry(s, from, p, closed, "sent while no session was open "+closed, "back", inventory.Pending)
		}) {
			return false
		}
		// The held message comes back only after the ack wait, so the hook is run until it has been shown.
		start := time.Now()
		err = r.drainUntilShown(p, from, heldMailWait, open, closed)
		s.ok(err == nil, p.name+"'s hook of "+r.cfg.prev+" runs and shows the waiting mail", "%v", err)
		s.note("%s: the hook was run for %s after the new session had started and scanned, waiting for %s", p.name, time.Since(start).Round(time.Second), open)
		for _, token := range []string{open, closed} {
			n := r.shownTimes(p, from, token)
			s.ok(n == 1, p.name+": waiting mail "+token+" arrives exactly once after going back", "shown %d times", n)
		}
		return true
	}

	if !goBack(alice, bob, "k01", "k02") {
		return
	}
	s.note("mixed pair: alice is back on %s, bob is on %s", r.cfg.prev, r.cfg.version)
	r.mixed(s, alice, bob, "back-mixed", "h")
	// Judged now: once Bob goes back, the previous release could deliver what the candidate did not.
	mixedShown := true
	for _, m := range []struct {
		token    string
		from, to *persona
	}{{"h01", alice, bob}, {"h02", bob, alice}} {
		n := r.shownTimes(m.to, m.from, m.token)
		mixedShown = s.ok(n == 1, m.to.name+" was shown "+m.token+" once in the mixed pair", "shown %d times", n) && mixedShown
	}
	if !mixedShown {
		return
	}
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
		kept := rowsUpTo(after, maxSeq(before))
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

// rowsUpTo is the rows numbered limit or lower.
func rowsUpTo(rows []inventory.Row, limit uint64) []inventory.Row {
	var kept []inventory.Row
	for _, row := range rows {
		if row.Seq <= limit {
			kept = append(kept, row)
		}
	}
	return kept
}

// awaitHeld waits until the server shows message seq of p's inbox delivered and not acknowledged, and everything before
// it acknowledged: the open session holds it. An earlier message can stay unacknowledged until the server has delivered
// it again, so wait must be longer than the ack wait. It asks with p's own credentials.
func (r *runner) awaitHeld(p *persona, seq uint64, wait time.Duration) error {
	addr, err := sap.NewAddress(owner, group, p.name)
	if err != nil {
		return err
	}
	servers, err := serversOf(p.cfg)
	if err != nil {
		return err
	}
	nc, err := nats.Connect(servers, nats.UserCredentials(filepath.Join(p.cfg, p.addr+".creds")), nats.RootCAs(filepath.Join(p.cfg, "ca.pem")),
		nats.CustomInboxPrefix(addr.InboxPrefix()), nats.Timeout(15*time.Second), nats.Name("at011 consumer check"))
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	cons, err := js.Consumer(ctx, addr.InboxStream(), store.Consumer)
	if err != nil {
		return err
	}
	seen := "nothing was read"
	for {
		ci, err := cons.Info(ctx)
		if err == nil {
			seen = fmt.Sprintf("delivered up to %d, acknowledged up to %d, %d unacknowledged", ci.Delivered.Stream, ci.AckFloor.Stream, ci.NumAckPending)
			if ci.Delivered.Stream == seq && ci.AckFloor.Stream == seq-1 && ci.NumAckPending == 1 {
				r.log.printf("  inbox consumer of %s: %s", p.addr, seen)
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("message %d is not held after %s: %s", seq, wait, seen)
		case <-time.After(500 * time.Millisecond):
		}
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
	for _, n := range release.UpgradePrograms {
		want, listed := sumsLine(r.prevSums, n+"-"+r.goos+"-"+r.goarch)
		got, _ := fileSHA(p.bin(n))
		all = s.ok(listed && got == want, p.name+": installed "+n+" is the published "+r.oldTag()+" build", "installed %s, published %s", got, want) && all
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
