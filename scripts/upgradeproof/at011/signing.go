package main

// The administrator's part of an upgrade whose page begins with it: the endpoint records are signed once, before any
// session is updated. The runner does the steps the page gives, with the page's own command.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bogworks/mash/scripts/upgradeproof/inventory"
)

const (
	modulePath = "github.com/bogworks/mash"
	notSigned  = "the endpoint records are not signed yet"
	// signedEndpoints is the number of records the setup of step 1 has: alice, bob and mallory.
	signedEndpoints = 3
)

// The administrator's steps the runner knows, in the order the page must give them.
const (
	admFinish  = "finish interrupted endpoint commands"
	admInstall = "install the new version where mashctl runs"
	admSign    = "sign the records"
	admEnding  = "check the ending line and exit 0"
	admDoctor  = "mashctl doctor ends with no problem"
)

var adminActions = []string{admFinish, admSign, admEnding, admInstall, admDoctor}

var firstNumberRE = regexp.MustCompile(`(?m)^\s*(\d+)[.)]\s+(.+)$`)

// splitAdmin separates the administrator's list from the per-machine list. The section has an administrator's list only
// when its numbering starts twice and the first list has the step that signs the records; otherwise every step is a
// per-machine step, so a step the runner does not know is still refused.
func splitAdmin(sect string) (admin, machine []string) {
	var lists [][]string
	for _, m := range firstNumberRE.FindAllStringSubmatch(sect, -1) {
		if n, _ := strconv.Atoi(m[1]); n == 1 || len(lists) == 0 {
			lists = append(lists, nil)
		}
		lists[len(lists)-1] = append(lists[len(lists)-1], strings.TrimSpace(m[2]))
	}
	if len(lists) == 2 {
		for _, st := range lists[0] {
			if strings.HasPrefix(strings.ToLower(st), "sign the records") {
				return lists[0], lists[1]
			}
		}
	}
	for _, l := range lists {
		machine = append(machine, l...)
	}
	return nil, machine
}

// adminProblem says what is wrong with the administrator's list, or "" when it is the known steps, each once, in order.
func adminProblem(steps []string, version string) string {
	known := []struct {
		act string
		re  *regexp.Regexp
	}{
		{admFinish, regexp.MustCompile("^Finish any `endpoint create`, `reissue` or `delete` that was interrupted: ")},
		{admSign, regexp.MustCompile(`^Sign the records, before you install ` + regexp.QuoteMeta(version) + ": signing needs no " +
			regexp.QuoteMeta(version) + " `mashctl`\\. With Go [0-9.]+ or newer:$")},
		{admEnding, regexp.MustCompile("^It ends with `Signed \\d+ now, 0 signed before\\.` and exit 0\\. ")},
		{admInstall, regexp.MustCompile(`^Now install ` + regexp.QuoteMeta(version) + ` there, with the lines of step 2 below\. `)},
		{admDoctor, regexp.MustCompile("^`mashctl doctor` ends with no problem\\.$")},
	}
	var got, unknown []string
	for _, st := range steps {
		found := false
		for _, k := range known {
			if k.re.MatchString(st) {
				got, found = append(got, k.act), true
				break
			}
		}
		if !found {
			unknown = append(unknown, st)
		}
	}
	if len(unknown) > 0 {
		return fmt.Sprintf("administrator steps the runner does not understand: %q", unknown)
	}
	if strings.Join(got, "|") != strings.Join(adminActions, "|") {
		return fmt.Sprintf("administrator steps: got %s; want %s", strings.Join(got, "; "), strings.Join(adminActions, "; "))
	}
	return ""
}

var goRunRE = regexp.MustCompile(`(?m)^\s*(go run ` + regexp.QuoteMeta(modulePath) + `/scripts/signrecords@v\S+)[ \t]*$`)

// signCommand is the one `go run` line of the section that signs the records, for this version.
func signCommand(sect, version string) (string, error) {
	m := goRunRE.FindAllStringSubmatch(sect, -1)
	if len(m) != 1 {
		return "", fmt.Errorf("the section has %d `go run` lines for signrecords, want 1", len(m))
	}
	if !strings.HasSuffix(m[0][1], "@v"+version) {
		return "", fmt.Errorf("the page's command %q is not for v%s", m[0][1], version)
	}
	return m[0][1], nil
}

// standInProxy makes a file GOPROXY that serves the candidate commit as the module at v<version>, which has no tag yet.
// It returns the proxy's folder and the sha256 of the module's zip.
func (r *runner) standInProxy() (string, string, error) {
	env := r.baseEnv()
	v := "v" + r.cfg.version
	root := filepath.Join(r.work, "goproxy")
	dir := filepath.Join(root, filepath.FromSlash(modulePath), "@v")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	zip := filepath.Join(dir, v+".zip")
	if res := r.run(env, r.src, time.Minute, "git", "archive", "--format=zip", "--prefix="+modulePath+"@"+v+"/", "-o", zip, r.cfg.commit); !res.ok() {
		return "", "", fmt.Errorf("git archive: %s", res.Out)
	}
	mod := r.run(env, r.src, time.Minute, "git", "show", r.cfg.commit+":go.mod")
	when := r.run(env, r.src, time.Minute, "git", "show", "-s", "--format=%cI", r.cfg.commit)
	if !mod.ok() || !when.ok() {
		return "", "", fmt.Errorf("read go.mod and the commit time: %s %s", mod.Out, when.Out)
	}
	info, _ := json.Marshal(map[string]string{"Version": v, "Time": strings.TrimSpace(when.Out)})
	for name, b := range map[string][]byte{v + ".mod": []byte(mod.Out), v + ".info": info, "list": []byte(v + "\n")} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			return "", "", err
		}
	}
	sum, err := fileSHA(zip)
	return root, sum, err
}

// adminUpgrade does the administrator's steps of the page, in its order, before any session is upgraded. It also shows
// that before the signing a session of the previous release works and the candidate says the records are not signed,
// and that after it the candidate gets its mail. That uses mallory, who is in no inventory that the proof judges.
func (r *runner) adminUpgrade(s *stepCtx) {
	admin, bob, mallory := r.personas["admin"], r.personas["bob"], r.personas["mallory"]
	s.note("administrator step: %s", admFinish)
	s.note("no endpoint command of this run was interrupted (each one exited 0), so there is none to finish")

	// The check before the upgrade, with the mashctl of the previous release, which a later step replaces.
	before := r.mashctl("doctor")
	s.ok(before.ok(), "mashctl doctor exits 0 before the upgrade", "exit %d", before.Code)

	// Before the signing. The session of the previous release stays open while the records are signed.
	s.note("mallory's %s session is opened before the signing, to show that it gets mail and so that signrecords can "+
		"take mallory's key from it. No signed issue record and no -key names that key here, so without a running "+
		"session or a credentials file the endpoint is listed as not signed, as step 4 of the page says", r.cfg.prev)
	old, ok := r.startSessionFor(s, mallory, 1)
	if !ok {
		return
	}
	r.showsMail(s, bob, mallory, "w01", "before the signing: a "+r.cfg.prev+" session gets its mail")
	probe := &persona{name: "probe", addr: mallory.addr, home: filepath.Join(r.work, "probe", "home"), cfg: mallory.cfg, st: filepath.Join(r.work, "probe", "state")}
	for _, d := range []string{probe.binDir(), probe.st} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			s.need(false, "make "+d, "%v", err)
			return
		}
	}
	b, err := os.ReadFile(filepath.Join(r.cand.dir, "mash-"+r.goos+"-"+r.goarch))
	if err == nil {
		err = os.WriteFile(probe.bin("mash"), b, 0o755)
	}
	if !s.need(err == nil, "make a throwaway copy of the candidate mash", "%v", err) {
		return
	}
	res := r.mash(probe, "send", probe.addr, "must not be sent before the signing")
	s.note("%s", strings.TrimSpace(res.Out))
	s.ok(!res.ok() && strings.Contains(res.Out, notSigned), "before the signing: mash "+r.cfg.version+" says the records are not signed", "exit %d", res.Code)

	s.note("administrator step: %s", admSign)
	out, code, ok := r.sign(s, admin)
	if !ok {
		return
	}
	s.note("administrator step: %s", admEnding)
	want := fmt.Sprintf("Signed %d now, 0 signed before.", signedEndpoints)
	s.ok(endsSigned(out, want), "signrecords ends with "+strconv.Quote(want)+" and its note on what was kept", "the output is above")
	s.ok(code == 0, "signrecords exits 0", "exit %d", code)

	s.note("administrator step: %s", admInstall)
	r.installCandidate(s, admin)
	r.checkServedSums(s)

	s.note("administrator step: %s", admDoctor)
	d := r.mashctl("doctor")
	s.note("%s", strings.TrimSpace(d.Out))
	s.ok(d.ok(), "mashctl doctor exits 0 after the signing", "exit %d", d.Code)

	exited, status := old.stop(30 * time.Second)
	s.ok(exited && status == 0, "the "+r.cfg.prev+" session that was open while the records were signed ends cleanly", "exited %v status %d", exited, status)
	ss, err := startSession(probe.name, probe.bin("mash"), r.sessionEnv(probe), filepath.Join(r.cfg.out, "evidence", "serve-probe.stderr"))
	if !s.ok(err == nil, "after the signing: a "+r.cfg.version+" session opens", "%v", err) {
		return
	}
	r.sessions[probe.name] = ss
	time.Sleep(6 * time.Second)
	r.showsMail(s, bob, probe, "w02", "after the signing: the "+r.cfg.version+" session gets its mail")
	exited, status = ss.stop(30 * time.Second)
	s.ok(exited && status == 0, "the throwaway "+r.cfg.version+" session ends cleanly", "exited %v status %d", exited, status)
}

// keptNote is what signrecords prints under its count when it wrote a signature. The page quotes the count as the
// ending; nothing but this note may follow it, so a record that was not signed cannot be listed there unnoticed.
const keptNote = "Notes, roles, hosts, labels, descriptions and capabilities were kept as they stood. " +
	"Nothing confirms them: look at them with mashctl endpoint show."

// endsSigned reports whether the output ends with the count line want, on a line of its own, and then keptNote (which
// the script folds over lines).
func endsSigned(out, want string) bool {
	_, after, ok := strings.Cut("\n"+out, "\n"+want+"\n")
	return ok && strings.Join(strings.Fields(after), " ") == keptNote
}

// showsMail sends one message from from to to and checks that to's hook shows it once.
func (r *runner) showsMail(s *stepCtx, from, to *persona, token, name string) {
	seq, err := r.sendMail(from, to, token, "for the signing demonstration "+token)
	if !s.ok(err == nil, name+": "+from.name+" sends "+token, "%v", err) {
		return
	}
	time.Sleep(3 * time.Second)
	err = r.drain(to)
	n := r.invOf(to.addr).Tally.Shown(inventory.ID{Seq: seq, Sender: from.addr, Nonce: token})
	s.ok(err == nil && n == 1, name, "shown %d times, %v", n, err)
}

// sign runs the page's command as the administrator. The module at v<version> comes from the candidate commit through a
// file GOPROXY, because the tag does not exist yet; its dependencies come from the public proxy.
func (r *runner) sign(s *stepCtx, admin *persona) (string, int, bool) {
	page, err := os.ReadFile(filepath.Join(r.src, "docs", "compatibility.md"))
	if !s.need(err == nil, "read the upgrade page", "%v", err) {
		return "", 0, false
	}
	sect, err := pageSection(string(page), r.cfg.prev, r.cfg.version)
	if !s.need(err == nil, "find the upgrade section", "%v", err) {
		return "", 0, false
	}
	line, err := signCommand(sect, r.cfg.version)
	if !s.need(err == nil, "the page gives the command that signs the records", "%v", err) {
		return "", 0, false
	}
	proxy, zipSHA, err := r.standInProxy()
	if !s.need(err == nil, "serve the candidate as "+modulePath+"@v"+r.cfg.version+" from a file GOPROXY", "%v", err) {
		return "", 0, false
	}
	gopath := filepath.Join(r.work, "sign-go")
	standIn := []string{"GOPROXY=file://" + proxy + ",https://proxy.golang.org", "GONOSUMDB=" + modulePath, "GOFLAGS=-modcacherw",
		"GOPATH=" + gopath, "GOCACHE=" + filepath.Join(r.work, "gocache")}
	s.note("the page's command: %s", line)
	s.note("environment of the stand-in for the tag, added to the administrator's: %s (module zip sha256 %s)", strings.Join(standIn, " "), zipSHA)
	f := strings.Fields(line)
	res := r.run(r.env(admin, false, false, standIn...), admin.home, compileTimeout, f[0], f[1:]...)
	s.note("output:\n%s", strings.TrimSpace(res.Out))
	got, err := fileSHA(filepath.Join(gopath, "pkg", "mod", "cache", "download", filepath.FromSlash(modulePath), "@v", "v"+r.cfg.version+".zip"))
	s.need(err == nil && got == zipSHA, "the program the command built is the candidate's source", "go downloaded %s, served %s, %v", got, zipSHA, err)
	return res.Out, res.Code, true
}
