package drive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bogworks/mash/scripts/scale/plan"
	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/rig"
	"github.com/bogworks/mash/scripts/scale/screen"
)

const commit = "3f2a91c000000000000000000000000000000000"

type result struct {
	code     int
	output   string // the verdicts
	progress string // the rows and the error
	dir      string
	rec      record.Record
	took     time.Duration
}

// runFake makes one whole run on the fake mesh, on a clock that does not wait.
func runFake(t *testing.T, m *mesh, o Options, cause error, interruptAfter time.Duration) result {
	t.Helper()
	var res result
	o.Commit, o.Profile, o.Out = commit, m.profile, t.TempDir()
	if o.Stage == nil {
		o.Stage = m.stage()
	}
	if o.Binaries == nil {
		o.Binaries = map[string]string{"mash": strings.Repeat("a", 64), "mashctl": strings.Repeat("b", 64)}
	}
	var out, errOut bytes.Buffer
	o.Stdout, o.Stderr = &out, &errOut
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if interruptAfter > 0 {
			timer := time.AfterFunc(interruptAfter, cancel)
			defer timer.Stop()
		}
		start := time.Now()
		res.code = Run(ctx, o, io.Discard, cause)
		res.took = time.Since(start)
		// The fake's pokes that were still on their way end with their sessions.
		time.Sleep(time.Minute)
	})
	res.output, res.progress, res.dir = out.String(), errOut.String(), o.Out
	if wide := append(tooWide(&out), tooWide(&errOut)...); len(wide) > 0 {
		t.Errorf("lines over 80 columns: %q", wide)
	}
	name, _, _ := Names(commit)
	rec, err := record.ReadFile(filepath.Join(o.Out, name))
	if err != nil {
		t.Fatalf("no record: %v\n%s", err, res.output)
	}
	res.rec = rec
	return res
}

func (r result) statuses() string {
	var s []string
	for _, c := range r.rec.Checks {
		s = append(s, string(c.Status))
	}
	return strings.Join(s, ",")
}

func lines(output, prefix string) int {
	n := 0
	for _, l := range strings.Split(output, "\n") {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

func checkLines(output string) int {
	return lines(output, "PASS  ") + lines(output, "FAIL  ") + lines(output, "NOT RUN  ")
}

func TestRunPasses(t *testing.T) {
	m := newMesh(record.Standard())
	r := runFake(t, m, Options{}, nil, 0)
	if r.code != 0 || r.rec.Result != record.Passed || checkLines(r.output) != 6 {
		t.Fatalf("code %d, result %s:\n%s", r.code, r.rec.Result, r.output)
	}
	if want := []string{"cut 3", "restore", "stop", "start"}; !slices.Equal(m.kinds, want) {
		t.Errorf("faults %v, want %v", m.kinds, want)
	}
	if r.took > 45*time.Minute {
		t.Errorf("the run takes %v", r.took)
	}
	t.Logf("took %v\n%s", r.took, r.output)
	if !slices.Contains(r.rec.Measurements, record.Measurement{Name: "network cut", Value: "interface removed"}) {
		t.Errorf("measurements %v", r.rec.Measurements)
	}
	// Every step is on the screen, in the order of a run.
	rest := r.progress
	for _, words := range []string{screen.Starting(100), screen.MailAmong(100), screen.NextWake(10), screen.Waking(10),
		screen.NextCut(3), screen.CutOff(3), screen.MachineBack(3), screen.NextStop(), screen.ServerStopped(),
		screen.ServerBack(100), screen.NextOff(), screen.MailboxOff(300), screen.MailboxBack(300), screen.Checking()} {
		_, after, found := strings.Cut(rest, words)
		if !found {
			t.Fatalf("%q is not on the screen, or out of order:\n%s", words, r.progress)
		}
		rest = after
	}
	for _, l := range strings.Split(r.progress, "\n") {
		if strings.Contains(l, screen.ServerStopped()) && (!strings.Contains(l, " 0/100 ") || !strings.Contains(l, " of 3:00)")) {
			t.Errorf("a row of the stopped server: %q", l)
		}
	}
}

// tries are the sends of a run's ledger by mark, and the marks of E2E-004 meant to be refused and to be sent after the
// server's start.
func tries(t *testing.T, r result) (sent map[string][]record.Event, refused, after []string) {
	t.Helper()
	_, _, dir := Names(commit)
	events, err := record.Read(filepath.Join(r.dir, dir, "ledger-fake-1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.New(record.Standard())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range p.Sends {
		switch {
		case s.Phase != record.E2E004:
		case s.ExpectRefused:
			refused = append(refused, s.Mark)
		case s.At > plan.StopAt:
			after = append(after, s.Mark)
		}
	}
	sent = map[string][]record.Event{}
	for _, e := range events {
		if e.Sent != nil {
			sent[e.Sent.Mark] = append(sent[e.Sent.Mark], e)
		}
	}
	return sent, refused, after
}

func TestRunRetriesWhileServerComesBack(t *testing.T) {
	for _, c := range []struct {
		name  string
		back  time.Duration
		taken bool
	}{{"accepted in time", 100 * time.Second, true}, {"never in time", 5 * time.Minute, false}} {
		t.Run(c.name, func(t *testing.T) {
			m := newMesh(record.Standard())
			m.back = c.back
			r := runFake(t, m, Options{}, nil, 0)
			sent, refused, after := tries(t, r)
			t.Logf("the judge says %s:\n%s", r.rec.Result, r.output)
			for _, mark := range refused {
				if len(sent[mark]) != 1 || sent[mark][0].Sent.Accepted {
					t.Errorf("%s, meant to be refused: %d tries", mark, len(sent[mark]))
				}
			}
			retried := 0
			for _, mark := range after {
				list := sent[mark]
				if len(list) == 0 {
					t.Fatalf("%s was not sent", mark)
				}
				for i, e := range list[1:] {
					if d := e.Time.Sub(list[i].Time); d < retryEvery || d > retryEvery+time.Second || list[i].Sent.Accepted {
						t.Errorf("%s: try %d came %v after one accepted=%v", mark, i+2, d, list[i].Sent.Accepted)
					}
				}
				if len(list) > 1 {
					retried++
				}
				last, span := list[len(list)-1], list[len(list)-1].Time.Sub(list[0].Time)
				if last.Sent.Accepted != c.taken || span > retryFor || (!c.taken && span < retryFor-2*retryEvery) {
					t.Errorf("%s: %d tries over %v, the last accepted=%v", mark, len(list), span, last.Sent.Accepted)
				}
			}
			if retried == 0 {
				t.Error("nothing was tried again")
			}
		})
	}
}

func TestRunFailsOnLostMail(t *testing.T) {
	m := newMesh(record.Standard())
	m.lose = record.Mark(1)
	r := runFake(t, m, Options{}, nil, 0)
	if r.code != 1 || r.rec.Result != record.Failed || r.rec.Checks[0].Status != record.Fail || checkLines(r.output) != 6 {
		t.Fatalf("code %d, checks %s:\n%s", r.code, r.statuses(), r.output)
	}
}

func TestRunFailsOnCutNotShown(t *testing.T) {
	m := newMesh(record.Standard())
	m.cutUnlisted = true
	r := runFake(t, m, Options{}, nil, 0)
	if r.code != 1 || r.rec.Checks[2].Status != record.Fail {
		t.Fatalf("code %d, checks %s:\n%s", r.code, r.statuses(), r.output)
	}
}

func TestRunInterrupted(t *testing.T) {
	r := runFake(t, newMesh(record.Standard()), Options{}, nil, 12*time.Minute)
	if r.code != 4 || r.rec.Result != record.CouldNotDecide || checkLines(r.output) != 6 ||
		r.rec.Checks[5].Status != record.NotRun {
		t.Fatalf("code %d, checks %s:\n%s", r.code, r.statuses(), r.output)
	}
}

func TestRunStandInWithoutPrompt(t *testing.T) {
	m := newMesh(record.Standard())
	m.noPrompt = true
	r := runFake(t, m, Options{}, nil, 0)
	if r.code != 4 || !strings.Contains(r.progress, "no mail was sent") ||
		!strings.Contains(r.progress, "does not know a command") || r.took > 10*time.Minute {
		t.Fatalf("code %d after %v:\n%s", r.code, r.took, r.output)
	}
}

func TestRunMachineDoesNotStart(t *testing.T) {
	stage := func(context.Context, string, func(context.Context, Env) error) (Outcome, error) {
		return Outcome{Removed: true}, errors.New("rig: machine 2 did not start")
	}
	r := runFake(t, newMesh(record.Standard()), Options{Stage: stage}, nil, 0)
	if r.code != 4 || checkLines(r.output) != 6 || lines(r.output, "NOT RUN  ") != 6 ||
		!strings.Contains(r.progress, "error: no mail was sent: rig: machine 2 did not start") ||
		!strings.Contains(r.progress, "See scale-3f2a91c.log") {
		t.Fatalf("code %d:\n%s", r.code, r.output)
	}
}

func TestRunWithoutStandIn(t *testing.T) {
	r := runFake(t, newMesh(record.Standard()), Options{Binaries: map[string]string{}},
		errors.New("there is no stand-in program (scripts/scale/standin)"), 0)
	if r.code != 4 || !strings.Contains(r.progress, "there is no stand-in program") || lines(r.output, "NOT RUN  ") != 6 {
		t.Fatalf("code %d:\n%s", r.code, r.output)
	}
}

// A secret in a file of the run keeps it from passing, and is not repeated.
func TestRunSecretIsNotAPass(t *testing.T) {
	m := newMesh(record.Standard())
	seed := "SUA" + strings.Repeat("B", 55)
	stage := func(ctx context.Context, dir string, fn func(context.Context, Env) error) (Outcome, error) {
		out, err := m.stage()(ctx, dir, fn)
		if werr := os.WriteFile(filepath.Join(dir, rig.ServerLogFile), []byte(seed+"\n"), 0o600); werr != nil {
			return out, werr
		}
		return out, err
	}
	r := runFake(t, m, Options{Stage: stage}, nil, 0)
	if r.code != 4 || r.rec.Result != record.CouldNotDecide || !strings.Contains(r.progress, "do not pass on") ||
		strings.Contains(r.output+r.progress, seed) {
		t.Fatalf("code %d:\n%s", r.code, r.output)
	}
}

type fakeExec struct {
	mu   chan struct{}
	args []string
	got  bytes.Buffer
}

func (f *fakeExec) Exec(_ context.Context, _ int, c rig.Command) (int, error) {
	f.args = c.Args
	// An event in two writes, then everything said to the program until its input ends.
	_, _ = io.WriteString(c.Stdout, `{"at":"2026-01-02T03:04:05Z","event":"arr`)
	_, _ = io.WriteString(c.Stdout, `ived","mark":"scale-000001","from":"alice.g1.n001","via":"hook","order":1}`+"\n")
	_, err := io.Copy(&f.got, c.Stdin)
	close(f.mu)
	return 0, err
}

func TestStandInProcess(t *testing.T) {
	x := &fakeExec{mu: make(chan struct{})}
	reports := make(chan Report, 1)
	s, err := NewStandIn(x, "tls://server:4222", io.Discard).Start(t.Context(),
		record.Endpoint{Address: "alice.g1.n002", Machine: 1}, func(r Report) { reports <- r },
		func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	if r := <-reports; r.What != Arrived || r.Order != 1 || r.Via != "hook" || r.At.IsZero() {
		t.Errorf("report %+v", r)
	}
	s.On()
	s.Send("alice.g1.n003", "Scale test mail.", record.Task)
	s.Prompt()
	s.Off()
	s.Close()
	<-x.mu
	want := `{"op":"on"}
{"kind":"task","mark":"Scale test mail.","op":"send","to":"alice.g1.n003"}
{"op":"prompt"}
{"op":"off"}
`
	if x.got.String() != want {
		t.Errorf("said %q", x.got.String())
	}
	if x.args[0] != rig.StandInPath || !slices.Contains(x.args, "/rig/home/.config/mash/alice.g1.n002.creds") {
		t.Errorf("ran %v", x.args)
	}
}

func TestParseWho(t *testing.T) {
	got, err := parseWho([]byte(`{"endpoints":[{"address":"alice.g1.n001","online":true},{"address":"alice.g1.n002","online":false}]}`))
	if err != nil || got["alice.g1.n001"] != record.Online || got["alice.g1.n002"] != record.Offline {
		t.Errorf("%v %v", got, err)
	}
	if _, err := parseWho([]byte(`{"error":"no"}`)); err == nil {
		t.Error("an error answer was taken for a list")
	}
}

// The script that finds the mash serve processes is run here on a process of the test's own.
func TestServingScript(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	p := exec.Command("sleep", "97.25")
	p.Env = append(os.Environ(), "MASH_ENDPOINT=alice.g1.n001")
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Process.Kill(); _ = p.Wait() }()
	out, err := exec.Command("sh", "-c", servingScript, "sh", "sleep 97.25").Output()
	if err != nil {
		t.Fatal(err)
	}
	procs := map[string]string{}
	parseServing(procs, string(out))
	if want := strconv.Itoa(p.Process.Pid) + " started "; !strings.HasPrefix(procs["alice.g1.n001"], want) {
		t.Errorf("found %v in %q", procs, out)
	}
}
