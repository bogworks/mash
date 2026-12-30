package drive

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/rig"
)

// secondHost is the options of a run on two hosts, and the loss of the connection to the second one.
type secondHost struct {
	lost chan struct{}
	once sync.Once
}

func (h *secondHost) lose() { h.once.Do(func() { close(h.lost) }) }

// on makes the run's options, on its clock; then, if given, sets up the loss.
func (h *secondHost) on(then func()) func(*Options) {
	return func(o *Options) {
		h.lost, h.once = make(chan struct{}), sync.Once{}
		o.Hosts, o.Lost, o.Second = 2, h.lost, "second"
		if then != nil {
			then()
		}
	}
}

const lostLine = "error: the connection to second was lost at "

// watched is the fake mesh's stage with each session's end at the test's hand.
type watched struct {
	StandIn
	exited []func(error)
	closed func() // called when a session is closed
}

type watchedSession struct {
	Session
	closed func()
}

func (s watchedSession) Close() {
	if s.closed != nil {
		s.closed()
	}
	s.Session.Close()
}

func (w *watched) Start(ctx context.Context, e record.Endpoint, report func(Report),
	exited func(error)) (Session, error) {
	w.exited = append(w.exited, exited)
	s, err := w.StandIn.Start(ctx, e, report, exited)
	return watchedSession{s, w.closed}, err
}

func (w *watched) stage(m *mesh) Stage {
	return func(ctx context.Context, dir string, fn func(context.Context, Env) error) (Outcome, error) {
		return m.stage()(ctx, dir, func(ctx context.Context, e Env) error {
			w.StandIn = e.StandIn
			e.StandIn = w
			return fn(ctx, e)
		})
	}
}

func TestRunOnTwoHosts(t *testing.T) {
	var h secondHost
	r := runFakeWith(t, newMesh(record.Standard()), Options{}, nil, 0, h.on(nil))
	if r.code != 0 || r.rec.Result != record.Passed || !strings.Contains(r.progress, "(containers on 2 hosts)") {
		t.Fatalf("code %d:\n%s%s", r.code, r.progress, r.output)
	}
	r = runFake(t, newMesh(record.Standard()), Options{}, nil, 0)
	if !strings.Contains(r.progress, "(containers on 1 host)") {
		t.Errorf("with no number of hosts:\n%s", r.progress)
	}
}

func TestRunLosesTheSecondHost(t *testing.T) {
	var h secondHost
	r := runFakeWith(t, newMesh(record.Standard()), Options{}, nil, 0,
		h.on(func() { time.AfterFunc(2*time.Minute, h.lose) }))
	if r.code != 5 || r.rec.Result != record.CouldNotDecide || !strings.Contains(r.progress, lostLine+"02:00") ||
		!strings.Contains(r.log, "error: the connection to second was lost") || r.took > 5*time.Minute {
		t.Fatalf("code %d after %v:\n%s%s", r.code, r.took, r.progress, r.output)
	}
}

// The sessions there may end before the loss is heard of: the loss is still what is said.
func TestRunSessionEndsAsTheHostIsLost(t *testing.T) {
	var h secondHost
	var w watched
	m := newMesh(record.Standard())
	r := runFakeWith(t, m, Options{Stage: w.stage(m)}, nil, 0, h.on(func() {
		time.AfterFunc(2*time.Minute, func() {
			w.exited[0](errors.New("the program ended"))
			time.AfterFunc(time.Second, h.lose)
		})
	}))
	if r.code != 5 || !strings.Contains(r.progress, lostLine) {
		t.Fatalf("code %d:\n%s%s", r.code, r.progress, r.output)
	}
}

// Lost when the phases are done and before the machines are taken down: six passes are not a PASS, a failure stays.
func TestRunLosesTheSecondHostAtTheEnd(t *testing.T) {
	for _, c := range []struct {
		name, lose string
		code       int
		result     record.Result
	}{
		{"all passed", "", 5, record.CouldNotDecide},
		{"a mail was lost", "lose", 1, record.Failed},
	} {
		t.Run(c.name, func(t *testing.T) {
			var h secondHost
			w := watched{closed: h.lose}
			m := newMesh(record.Standard())
			if c.lose != "" {
				p := runFake(t, newMesh(record.Standard()), Options{}, nil, 0)
				sent, _, _ := tries(t, p)
				for mark := range sent {
					if m.lose == "" || mark < m.lose { // the first: a mail of the flow
						m.lose = mark
					}
				}
			}
			r := runFakeWith(t, m, Options{Stage: w.stage(m)}, nil, 0, h.on(nil))
			if r.code != c.code || r.rec.Result != c.result || !strings.Contains(r.progress, lostLine) {
				t.Fatalf("code %d, result %s:\n%s%s", r.code, r.rec.Result, r.progress, r.output)
			}
			if c.lose == "" && r.statuses() != "PASS,PASS,PASS,PASS,PASS,PASS" {
				t.Errorf("checks %s", r.statuses())
			}
		})
	}
}

// A loss while the machines are taken down, after the run, changes no verdict.
func TestRunLosesTheSecondHostAtRemoval(t *testing.T) {
	var h secondHost
	m := newMesh(record.Standard())
	stage := func(ctx context.Context, dir string, fn func(context.Context, Env) error) (Outcome, error) {
		out, err := m.stage()(ctx, dir, fn)
		h.lose()
		return out, err
	}
	r := runFakeWith(t, m, Options{Stage: stage}, nil, 0, h.on(nil))
	if r.code != 0 || r.rec.Result != record.Passed {
		t.Fatalf("code %d:\n%s%s", r.code, r.progress, r.output)
	}
}

func TestRunSecondHostLostBeforeTheMachines(t *testing.T) {
	var h secondHost
	stage := func(context.Context, string, func(context.Context, Env) error) (Outcome, error) {
		t.Error("the stage was run")
		return Outcome{Removed: true}, nil
	}
	r := runFakeWith(t, newMesh(record.Standard()), Options{Stage: stage}, nil, 0, h.on(func() { h.lose() }))
	if r.code != 5 || lines(r.output, "NOT RUN  ") != 6 || !strings.Contains(r.progress, lostLine) {
		t.Fatalf("code %d:\n%s%s", r.code, r.progress, r.output)
	}

	// While they start: the start is ended, and its error is not what is said.
	stage = func(ctx context.Context, _ string, _ func(context.Context, Env) error) (Outcome, error) {
		time.AfterFunc(time.Second, h.lose)
		<-ctx.Done()
		return Outcome{Removed: true}, errors.New("rig: interrupted")
	}
	r = runFakeWith(t, newMesh(record.Standard()), Options{Stage: stage}, nil, 0, h.on(nil))
	if r.code != 5 || !strings.Contains(r.progress, lostLine+"00:01") {
		t.Fatalf("code %d:\n%s%s", r.code, r.progress, r.output)
	}
}

func TestRunCancelledBeforeTheSecondHostIsLost(t *testing.T) {
	var h secondHost
	m := newMesh(record.Standard())
	r := runFakeWith(t, m, Options{}, nil, time.Minute,
		h.on(func() { time.AfterFunc(time.Minute+time.Millisecond, h.lose) }))
	if r.code != Cancelled || !strings.Contains(r.progress, "error: cancelled at 01:00") {
		t.Fatalf("code %d:\n%s%s", r.code, r.progress, r.output)
	}
}

func sha(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

func epochNow() string {
	now := time.Now()
	return fmt.Sprintf("%d.%06d\n", now.Unix(), now.Nanosecond()/1000)
}

// rigRuntime answers the rig as podman would, on two hosts.
type rigRuntime struct {
	mu   sync.Mutex
	sums string
}

func (f *rigRuntime) Run(_ context.Context, c rig.Cmd) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c.Stdin != nil {
		_, _ = io.Copy(io.Discard, c.Stdin)
	}
	line, out := strings.Join(c.Argv, " "), "id1"
	switch {
	case slices.Contains(c.Argv, "sha256sum"):
		out = f.sums
	case strings.Contains(line, "/dev/tcp/$1"):
		out = "1.000000 1.000500\n"
	case strings.Contains(line, "EPOCHREALTIME"):
		out = epochNow()
	}
	if c.Stdout != nil {
		_, _ = io.WriteString(c.Stdout, out)
	}
	return 0, nil
}

// The rig's measurements of the other host's machine are among the stage's.
func TestRigStageMeasurements(t *testing.T) {
	bin, f := t.TempDir(), &rigRuntime{}
	cfg := rig.Config{Profile: record.Profile{Endpoints: 4, Machines: 3}, Runtime: f, SampleEvery: time.Hour,
		Publish: "192.0.2.10:14222",
		Remote:  []rig.RemoteHost{{Name: "second", Socket: "/tmp/second.sock", Machines: []int{2}}}}
	programs := map[string]*string{"mash": &cfg.Mash, "mashctl": &cfg.Mashctl, "nats-server": &cfg.NATSServer,
		"standin": &cfg.StandIn}
	for name, p := range programs {
		*p = filepath.Join(bin, name)
		if err := os.WriteFile(*p, []byte(name), 0o755); err != nil {
			t.Fatal(err)
		}
		f.sums += sha(name) + "  " + name + "\n"
	}
	out, err := RigStage(cfg, bin, io.Discard)(context.Background(), filepath.Join(t.TempDir(), "run"),
		func(context.Context, Env) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	want := record.Measurement{Name: "machine 2 round trip to the server", Value: "0.50", Unit: "ms"}
	if !slices.Contains(out.Measurements, want) || !slices.ContainsFunc(out.Measurements, func(m record.Measurement) bool {
		return m.Name == "machine 2 clock ahead"
	}) {
		t.Errorf("measurements %v", out.Measurements)
	}
}
