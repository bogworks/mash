//go:build e2e

package policye2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/listset"
)

// recordExtra is record for coverage outside the counted scenarios of the addendum: the receipt heads it
// "Extra coverage (not a counted scenario)", and the eight scenarios stay eight.
func recordExtra(t *testing.T) {
	t.Helper()
	note("\n## Extra coverage (not a counted scenario): %s", t.Name())
	t.Cleanup(func() {
		switch {
		case t.Failed():
			note("\nFAIL (extra): %s", t.Name())
		case t.Skipped():
			note("\nSKIP (extra): %s", t.Name())
		default:
			note("\nPASS (extra): %s", t.Name())
		}
	})
}

// natsPID is the pid of the deployment's nats-server, as the setup script recorded it.
func (d *deployment) natsPID(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(d.nats, "server.pid"))
	if err != nil {
		t.Fatalf("the server's pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0]))
	if err != nil || pid <= 1 {
		t.Fatalf("the server's pid file does not hold a pid")
	}
	// ps(1) rather than /proc: the same on Linux and macOS. The name may be a path (macOS), so compare its base.
	comm, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil || filepath.Base(strings.TrimSpace(string(comm))) != "nats-server" {
		t.Fatalf("pid %d is not a nats-server (ps comm %q, err %v)", pid, comm, err)
	}
	return pid
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(interface{ ExitCode() int }); ok {
		return ee.ExitCode()
	}
	return -1
}

// everyRecordRead says whether v holds the generation of every server of the cluster, each from the server's own record.
func (v shownPolicy) everyRecordRead() bool {
	if !v.ServersAsked || !v.ServersComplete || len(v.Servers) == 0 {
		return false
	}
	for _, s := range v.Servers {
		if s.Generation == nil {
			return false
		}
	}
	return true
}

// killedApply starts a real `mashctl-policy policy apply file`, kills it with SIGKILL (by its recorded pid) once the
// pending record is written, and says whether the kill landed before the apply finished. mashctl prints nothing until the
// end, so the pending record in the ledger (written before the first push) is the marker. The nats-server is frozen
// (SIGSTOP, by its recorded pid) between the marker and the kill, so the push and the gate cannot finish first; it is
// continued (SIGCONT) before this returns.
func (d *deployment) killedApply(ctx context.Context, t *testing.T, file string, gen uint64) (landed bool) {
	t.Helper()
	v := d.driver(ctx, t)
	srv := d.natsPID(t)
	args := []string{ctlPolicy, "policy", "apply", file}
	e := append(d.adminEnv(), "MASH_FEATURES=policy", "MASH_POLICY_BUCKET="+policyBucketPattern())
	h := host{name: "mash-a"}
	// env(1) execs mashctl-policy, so the pid of this process is the mashctl process, not a wrapper.
	c := h.cmd(context.Background(), e, args...)
	var buf bytes.Buffer
	c.Stdout, c.Stderr = &buf, &buf
	if err := c.Start(); err != nil {
		t.Fatalf("start apply: %v", err)
	}
	pid := c.Process.Pid
	exited := make(chan error, 1)
	go func() { exited <- c.Wait() }()
	note("```\n$ %s\n(started in the background; pid %d; to be killed with SIGKILL once generation %d is pending)\n```\n", h.show(e, args...), pid, gen)

	var werr error
	deadline := time.Now().Add(60 * time.Second)
	for {
		if rec, ok, err := v.ledger.Pending(); err == nil && ok && rec.Generation == gen {
			break
		}
		select {
		case werr = <-exited:
			recordCommand("(the apply ended before the pending record was seen)", buf.String(), exitCode(werr))
			return false
		case <-ctx.Done():
			_ = c.Process.Kill()
			<-exited
			t.Fatalf("the test timed out waiting for the pending record")
		case <-time.After(5 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			_ = c.Process.Kill()
			<-exited
			t.Fatalf("generation %d never became pending within 60s; output:\n%s", gen, buf.String())
		}
	}

	_ = syscall.Kill(srv, syscall.SIGSTOP)
	// Process.Signal, not syscall.Kill: once the Wait goroutine has reaped the process (it finished by itself), the pid
	// may be reused, and Signal then returns os.ErrProcessDone instead of signalling another process.
	killErr := c.Process.Signal(syscall.SIGKILL)
	select {
	case werr = <-exited:
	case <-time.After(30 * time.Second):
		_ = syscall.Kill(srv, syscall.SIGCONT)
		t.Fatalf("the killed apply (pid %d) did not exit", pid)
	}
	if err := syscall.Kill(srv, syscall.SIGCONT); err != nil {
		t.Fatalf("continue the server (pid %d): %v", srv, err)
	}
	ws, _ := c.ProcessState.Sys().(syscall.WaitStatus)
	if ws.Signaled() && ws.Signal() == syscall.SIGKILL {
		// The server was frozen only after the marker: if it had taken the push before that (or takes it from the socket
		// now), the kill is not a kill before the push and this attempt does not test what the cases claim. Give a push
		// in flight a moment, then require that no server holds the pending generation (else the run says so and fails).
		time.Sleep(time.Second)
		// a view whose probe failed, or a server whose record was not read, reports 0 servers on the generation, which would
		// pass the check below: ask until it has the generation of every server
		v := d.shown(ctx, t)
		for i := 1; i < 5 && !v.everyRecordRead(); i++ {
			select {
			case <-time.After(2 * time.Second):
			case <-ctx.Done():
				t.Fatalf("the test timed out asking the servers for their records")
			}
			v = d.shown(ctx, t)
		}
		if !v.everyRecordRead() {
			t.Fatalf("the record of every server could not be read in 5 tries, so this run cannot say whether the push was taken before the kill")
		}
		if v.PendingGeneration != nil && v.ServersOnTarget > 0 {
			// a retry cannot follow: the pending record is now another file's, and the next apply would refuse it
			t.Fatalf("a server already holds generation %d: the push was taken before the kill, so this run did not test a kill before the push; run it again", gen)
		}
		note("```\n$ kill -KILL %d  (nats-server pid %d stopped before and continued after)\nthe apply ended by signal: %v\n```\n", pid, srv, ws.Signal())
		return true
	}
	// it ended by itself between the marker and the kill: the kill missed
	recordCommand("(the apply ended before the kill reached it; kill error: "+fmt.Sprint(killErr)+")", buf.String(), exitCode(werr))
	return false
}

// killedCase puts a file with rules(attempt) on the next generation through a killed apply, trying again with the next
// rules (and generation) when the kill missed because the apply finished first. It returns the file and the pending
// generation of the attempt that landed; after it, show says that generation is pending and the one before it is recorded.
func (d *deployment) killedCase(ctx context.Context, t *testing.T, name string, rules func(attempt int) []listset.FileRule) (file string, gen uint64) {
	t.Helper()
	const attempts = 4 // the number of variants the cases give
	for a := 0; a < attempts; a++ {
		gen = d.shown(ctx, t).Generation + 1
		doc := groupDoc(rules(a), nil)
		file = filepath.Join(d.dir, fmt.Sprintf("%s-%d.json", name, a))
		if err := os.WriteFile(file, doc, 0o600); err != nil {
			t.Fatal(err)
		}
		note("policy file %s-%d.json:\n```\n%s\n```", name, a, doc)
		if d.killedApply(ctx, t, file, gen) {
			step(t, "%s: attempt %d killed mashctl (SIGKILL) with generation %d pending", name, a+1, gen)
			return file, gen
		}
		step(t, "%s: attempt %d missed (the apply finished before the kill); trying the next generation", name, a+1)
	}
	t.Fatalf("%s: the kill missed on every one of %d attempts: the apply always finished before it could be killed", name, attempts)
	return "", 0
}

// Extra coverage for #2372 (not a counted scenario): a real `mashctl policy apply` process killed with SIGKILL after the
// pending record is written. The next `apply` of the same file, and in a second case `apply --finish`, resolve it.
func TestExtraApplyKilledMidRun(t *testing.T) {
	recordExtra(t)
	d := newDeployment(t, "killed", t.Cleanup)
	ctx := ctxT(t)
	d.migrate(ctx, t)
	d.driver(ctx, t) // makes the policy bucket

	file1 := filepath.Join(d.dir, "policy1.json")
	if err := os.WriteFile(file1, groupDoc(devToDev(), nil), 0o600); err != nil {
		t.Fatal(err)
	}
	r := d.policyCtl(ctx, nil, "apply", file1)
	wantOut(t, "apply", r, 0, "applied: generation 1 is in force")
	d.wantShown(ctx, t, 1, 0)
	d.expectMailRefused(ctx, t, design, deploy)

	// Case 1: killed apply, then the same file again. The attempts differ in an extra ops -> ops rule (none, mail, prompt,
	// mail and prompt), so each compiles to a new policy and so to a new generation; every variant allows dev -> ops mail.
	// (status and heartbeat are allowed by default, so a rule that only adds them would compile to the same policy.)
	extra := [][]listset.Verb{nil, {listset.Mail}, {listset.Prompt}, {listset.Mail, listset.Prompt}}
	rules1 := func(a int) []listset.FileRule {
		rs := append(devToDev(), rule("dev", "ops", "", listset.Mail))
		if extra[a] != nil {
			rs = append(rs, rule("ops", "ops", "", extra[a]...))
		}
		return rs
	}
	file2, gen := d.killedCase(ctx, t, "case1", rules1)
	d.wantShown(ctx, t, gen-1, gen)
	r = d.policyCtl(ctx, nil, "apply", file2)
	wantOut(t, "apply of the same file after the kill", r, 0, fmt.Sprintf("applied: generation %d is in force", gen))
	d.wantShown(ctx, t, gen, 0)
	d.expectMail(ctx, t, design, deploy)
	d.expectMail(ctx, t, design, build)
	d.expectMailRefused(ctx, t, deploy, design) // not in the file

	// Case 2: killed apply of the next generation, then --finish. Every variant also allows ops -> dev mail; the variants are those of case 1.
	rules2 := func(a int) []listset.FileRule {
		rs := append(rules1(0), rule("ops", "dev", "", listset.Mail))
		if extra[a] != nil {
			rs = append(rs, rule("ops", "ops", "", extra[a]...))
		}
		return rs
	}
	_, gen = d.killedCase(ctx, t, "case2", rules2)
	d.wantShown(ctx, t, gen-1, gen)
	r = d.policyCtl(ctx, nil, "apply", "--finish")
	wantOut(t, "apply --finish after the kill", r, 0, fmt.Sprintf("applied: generation %d is in force", gen))
	d.wantShown(ctx, t, gen, 0)
	d.expectMail(ctx, t, deploy, design)
	d.expectMail(ctx, t, design, deploy)
}
