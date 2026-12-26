package main

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/release"
	"github.com/bogworks/mash/scripts/upgradeproof/inventory"
)

const ghMissingWarning = "warning: gh not found: checked checksums only, not verified"

// The actions of an upgrade, which the runner knows how to carry out. Every release's notes and the upgrade page give
// them in the order of upgradeActions.
const (
	actCheck   = "check: mash version and mash doctor, mashctl doctor"
	actInstall = "install both programs"
	actPlugins = "update the plugin"
	actRestart = "restart each session"
	actAfter   = "check again"
)

// upgradeActions is the canonical order of the five actions of an upgrade; it names no version.
var upgradeActions = []string{actCheck, actInstall, actPlugins, actRestart, actAfter}

var numberedRE = regexp.MustCompile(`(?m)^\s*\d+[.)]\s+(.+)$`)

// upgradeHeadRE reads a heading "Upgrading from <from>"; the rest of the line is kept for the "to" clause. The from
// version takes an optional leading "v" and is a whole token, so 0.6.1 never matches 0.6.10 and 0.6.0 never matches
// 0.6.0-rc.1: it ends at end of line, at whitespace, or at one of ,;:) ; a "." ends it only at end of line or before
// whitespace (a trailing period), never before a digit or a letter.
var upgradeHeadRE = regexp.MustCompile(`(?i)upgrading from v?(\d+(?:\.\d+)*)((?:[\s,;:)].*|\.(?:\s.*)?)?)$`)

// toClauseRE finds the word "to" after whitespace in the text that follows the from version; group 1 is what follows it.
var toClauseRE = regexp.MustCompile(`(?i)\sto(?:\s+(.*))?$`)

// headVersionRE is a whole version, with an optional leading "v".
var headVersionRE = regexp.MustCompile(`^v?(\d+(?:\.\d+)*)$`)

// headMatches reports whether the heading line is the upgrade section from prev to version: it names "from <prev>" and
// either names "to <version>" exactly or names no destination (an older page heading such as "Upgrading from 0.5.8").
// A heading that names a different destination does not match. A "to" clause that is not a version (to the next
// release, to v0.6.x) is an error when the heading is from prev: a destination that cannot be read must not pass as
// no destination. Both versions take an optional leading "v".
func headMatches(line, prev, version string) (bool, error) {
	m := upgradeHeadRE.FindStringSubmatch(line)
	if m == nil || m[1] != prev {
		return false, nil
	}
	t := toClauseRE.FindStringSubmatch(m[2])
	if t == nil {
		return true, nil
	}
	tok := ""
	if f := strings.Fields(t[1]); len(f) > 0 {
		tok = strings.TrimRight(f[0], ".,;:)")
	}
	v := headVersionRE.FindStringSubmatch(tok)
	if v == nil {
		return false, fmt.Errorf("the destination of the heading %q is not a version", strings.TrimSpace(line))
	}
	return v[1] == version, nil
}

// pageSection is the text of the section "Upgrading from <prev> to <version>" of the page, or empty if there is none.
// A heading matches when it names the previous version and either names the candidate as its destination or names none
// (headMatches). The section runs to the next heading of its level or above. More than one matching heading is
// ambiguous and is an error, not a silent pick; no match is empty text and no error.
func pageSection(page, prev, version string) (string, error) {
	lines := strings.Split(page, "\n")
	var starts []int
	for i, l := range lines {
		if !strings.HasPrefix(l, "#") {
			continue
		}
		ok, err := headMatches(l, prev, version)
		if err != nil {
			return "", fmt.Errorf("line %d: %w", i+1, err)
		}
		if ok {
			starts = append(starts, i)
		}
	}
	switch len(starts) {
	case 0:
		return "", nil
	case 1:
	default:
		return "", fmt.Errorf("%d headings match \"Upgrading from %s to %s\" (lines %s); the upgrade section is ambiguous", len(starts), prev, version, joinInts(starts))
	}
	first := starts[0]
	level := len(lines[first]) - len(strings.TrimLeft(lines[first], "#"))
	var sect []string
	for _, l := range lines[first+1:] {
		if strings.HasPrefix(l, "#") && len(l)-len(strings.TrimLeft(l, "#")) <= level {
			break
		}
		sect = append(sect, l)
	}
	return strings.Join(sect, "\n"), nil
}

// joinInts lists 1-based line numbers for the ambiguity message.
func joinInts(idx []int) string {
	var out []string
	for _, i := range idx {
		out = append(out, fmt.Sprint(i+1))
	}
	return strings.Join(out, ", ")
}

// pageSteps is the numbered steps of the section "Upgrading from <prev> to <version>" of the page, or none. An
// ambiguous section is an error.
func pageSteps(page, prev, version string) ([]string, error) {
	sect, err := pageSection(page, prev, version)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range numberedRE.FindAllStringSubmatch(sect, -1) {
		out = append(out, strings.TrimSpace(m[1]))
	}
	return out, nil
}

var headingRE = regexp.MustCompile(`^(#+)\s+(.*)$`)

// notesSteps is the numbered steps of the first section of a release notes document whose heading starts with
// "Upgrading" (any case). The section runs to the next heading of its level or above. No such section gives none.
func notesSteps(notes string) []string {
	in, level := false, 0
	var sect []string
	for _, l := range strings.Split(notes, "\n") {
		if m := headingRE.FindStringSubmatch(l); m != nil {
			if in && len(m[1]) <= level {
				break
			}
			if !in && strings.HasPrefix(strings.ToLower(strings.TrimSpace(m[2])), "upgrading") {
				in, level = true, len(m[1])
				continue
			}
		}
		if in {
			sect = append(sect, l)
		}
	}
	var out []string
	for _, m := range numberedRE.FindAllStringSubmatch(strings.Join(sect, "\n"), -1) {
		out = append(out, strings.TrimSpace(m[1]))
	}
	return out
}

// orderFrom maps each page step to the action it asks for. ok is false when a step is not one the runner knows.
func orderFrom(steps []string) (order []string, unknown []string) {
	for _, st := range steps {
		// A step is named by its first sentence; the rest explains (step 3 of 0.6.0 says "installs" of the plugin).
		l := strings.ToLower(st)
		if i := strings.Index(l, ". "); i >= 0 {
			l = l[:i]
		}
		switch {
		case strings.Contains(l, "restart"):
			order = append(order, actRestart)
		case strings.Contains(l, "install"):
			order = append(order, actInstall)
		case strings.Contains(l, "plugin"):
			order = append(order, actPlugins)
		case strings.Contains(l, "doctor") || strings.Contains(l, "version") || strings.Contains(l, "check"):
			if len(order) > 0 && order[len(order)-1] != actPlugins && containsAct(order, actInstall) {
				order = append(order, actAfter)
			} else {
				order = append(order, actCheck)
			}
		default:
			unknown = append(unknown, st)
		}
	}
	return order, unknown
}

// orderProblem says what is wrong with the order the page gives, or "" when it is exactly the five actions of an
// upgrade, each once, in order, and every step is one the runner knows.
func orderProblem(order, unknown []string) string {
	var bad []string
	if len(unknown) > 0 {
		bad = append(bad, fmt.Sprintf("steps the runner does not understand: %q", unknown))
	}
	var missing []string
	for _, a := range upgradeActions {
		if !containsAct(order, a) {
			missing = append(missing, a)
		}
	}
	if len(missing) > 0 {
		bad = append(bad, fmt.Sprintf("missing: %s", strings.Join(missing, "; ")))
	}
	if len(unknown) == 0 && len(missing) == 0 && strings.Join(order, "|") != strings.Join(upgradeActions, "|") {
		bad = append(bad, fmt.Sprintf("the actions are repeated or out of order: got %s; want %s", strings.Join(order, "; "), strings.Join(upgradeActions, "; ")))
	}
	return strings.Join(bad, "; ")
}

func containsAct(order []string, a string) bool {
	for _, o := range order {
		if o == a {
			return true
		}
	}
	return false
}

// upgrade carries one persona through the upgrade page's order. During the mixed period the other persona is untouched.
// The REQ-023 checks sit between the install and the restart.
func (r *runner) upgrade(s *stepCtx, p *persona, order []string, mailFrom *persona, token string, withAdmin bool) bool {
	old := r.sessions[p.name]
	var before proc
	for _, pr := range r.procs {
		if pr.Persona == p.name {
			before = pr
		}
	}
	oldVer := r.cfg.prev
	newVer := r.cfg.version
	for _, act := range order {
		s.note("upgrade page order: %s", act)
		switch act {
		case actCheck, actAfter:
			bin := p.bin("mash")
			v := r.run(r.env(p, false, false), p.home, time.Minute, bin, "version")
			d := r.run(r.env(p, false, false), p.home, doctorTimeout, bin, "doctor")
			ctl := r.mashctl("doctor")
			if act == actCheck {
				s.ok(strings.Contains(v.Out, oldVer), p.name+": mash version reports "+oldVer+" before the upgrade", "%s", strings.TrimSpace(v.Out))
				s.ok(d.ok(), p.name+": mash doctor exits 0 before the upgrade", "exit %d", d.Code)
				s.ok(ctl.ok(), "mashctl doctor exits 0 before the upgrade", "exit %d", ctl.Code)
			} else {
				s.ok(strings.Contains(v.Out, newVer), p.name+": mash version reports "+newVer+" after the upgrade", "%s", strings.TrimSpace(v.Out))
				s.ok(d.ok(), p.name+": mash doctor exits 0 after the upgrade", "exit %d", d.Code)
				s.ok(ctl.ok(), "mashctl doctor exits 0 after the upgrade", "exit %d", ctl.Code)
			}
		case actInstall:
			targets := []*persona{p}
			if withAdmin {
				targets = append(targets, r.personas["admin"])
			}
			for _, t := range targets {
				r.installCandidate(s, t)
			}
			r.checkServedSums(s)
		case actPlugins:
			s.note("update the plugin: there is no Claude Code in this guest, so the plugin step does not apply (recorded, not skipped silently)")
		case actRestart:
			// REQ-023: the open session, before it is restarted.
			s.ok(old.alive(), p.name+" REQ-023: the open session is alive after the install", "pid %d", before.PID)
			ver, err := old.reportedVersion()
			s.ok(err == nil && ver == oldVer, p.name+" REQ-023: the open session still reports "+oldVer, "reports %q %v", ver, err)
			path, sum, ok := exeInfo(before.PID)
			if ok {
				s.ok(sum == before.ExeSHA256, p.name+" REQ-023: the open session's executable is unchanged", "path %s, sha256 %s, recorded %s", path, sum, before.ExeSHA256)
			} else {
				s.note("%s: the OS does not show the running executable, so its digest cannot be compared", p.name)
			}
			if mailFrom != nil {
				if r.mailEntry(s, mailFrom, p, token, "sent after the install, before the restart "+token, "step3", inventory.Pending) {
					time.Sleep(3 * time.Second)
					// The hook of the session (the new program) shows what the open session spooled.
					err := r.drain(p)
					s.ok(err == nil, p.name+" REQ-023: the open session still receives mail (its hook shows it)", "%v", err)
					got := r.invOf(p.addr).Tally.Shown(inventory.ID{Seq: seqOf(r, p.addr, token), Sender: mailFrom.addr, Nonce: token})
					s.ok(got == 1, p.name+" REQ-023: "+token+" arrived while the old session was open", "shown %d times", got)
				}
			}
			exited, status := old.stop(30 * time.Second)
			s.ok(exited && status == 0, p.name+": the old session ends cleanly when its input closes", "exited %v status %d", exited, status)
			ss, ok := r.startSessionFor(s, p, 2)
			if !ok {
				return false
			}
			pr := r.recordProc(s, p, ss)
			s.ok(pr.Reported == newVer, p.name+" REQ-023: after the restart the session reports "+newVer, "reports %s", pr.Reported)
			s.ok(pr.PID != before.PID, p.name+": the restarted session is a new process", "pid %d, was %d", pr.PID, before.PID)
			time.Sleep(6 * time.Second) // the new session scans the stored mail before it delivers
		}
	}
	return true
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// installCandidate installs the candidate for t from the mirror and checks what was installed.
func (r *runner) installCandidate(s *stepCtx, t *persona) {
	newVer := r.cfg.version
	mark := len(r.mir.requests())
	res := r.install(t, filepath.Join(r.cand.dir, "install.sh"), "v"+newVer, r.mir.base, false)
	s.ok(res.ok(), t.name+": install.sh v"+newVer+" without gh exits 0", "exit %d", res.Code)
	s.ok(strings.Contains(res.Out, ghMissingWarning), t.name+": install.sh printed the warning that gh was not found", "")
	got := map[string]string{}
	for _, n := range []string{"mash", "mashctl"} {
		got[n], _ = fileSHA(t.bin(n))
		want := r.cand.hashes[release.Binary{Program: n, Target: release.Target{GOOS: r.goos, GOARCH: r.goarch}}]
		s.ok(got[n] == want, t.name+": installed "+n+" is the candidate build", "installed %s, built %s", got[n], want)
	}
	fetched := r.mir.requestedFiles(mark)
	s.ok(contains(fetched, "SHA256SUMS"), t.name+": install.sh fetched SHA256SUMS from the mirror", "fetched %v", fetched)
}

// checkServedSums fetches SHA256SUMS from the mirror like a client would and holds it to the candidate's digests.
func (r *runner) checkServedSums(s *stepCtx) {
	pool := x509.NewCertPool()
	pem, _ := os.ReadFile(r.mir.caPath)
	pool.AppendCertsFromPEM(pem)
	c := &http.Client{Timeout: time.Minute, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	resp, err := c.Get(r.mir.base + "/SHA256SUMS")
	if !s.need(err == nil, "fetch SHA256SUMS from the mirror", "%v", err) {
		return
	}
	defer resp.Body.Close()
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	served := b.String()
	s.ok(sumBytes([]byte(served)) == r.cand.sumsSHA, "the served SHA256SUMS is the one made for the candidate", "sha256 %s", sumBytes([]byte(served)))
	for _, n := range []string{"mash", "mashctl"} {
		name := fmt.Sprintf("%s-%s-%s", n, r.goos, r.goarch)
		d, ok := sumsLine(served, name)
		want := r.cand.hashes[release.Binary{Program: n, Target: release.Target{GOOS: r.goos, GOARCH: r.goarch}}]
		s.ok(ok && d == want, "the served SHA256SUMS lists the candidate digest of "+name, "served %s built %s", d, want)
	}
	d, ok := sumsLine(served, "install.sh")
	s.ok(ok && d == r.cand.installS, "the served SHA256SUMS lists the candidate's install.sh", "served %s", d)
}
