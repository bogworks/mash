package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/testenv"
	"github.com/bogworks/mash/scripts/scale/record"
)

// envTry turns on the try with real processes. It runs only in a container made for it.
const envTry = "STANDIN_TRY"

// How long the whole try, one command's answer and one arrival may take, and how long an fyi is watched.
const (
	tryWait     = 8 * time.Minute
	answerWait  = time.Minute
	arrivalWait = 3 * time.Minute
	quietFor    = time.Minute
)

type proc struct {
	name   string
	in     io.WriteCloser
	cmd    *exec.Cmd
	mu     sync.Mutex
	events []Event
}

func (p *proc) say(t *testing.T, c command) {
	b, _ := json.Marshal(c)
	if _, err := p.in.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
}

func (p *proc) find(match func(Event) bool) []Event {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []Event
	for _, e := range p.events {
		if match(e) {
			out = append(out, e)
		}
	}
	return out
}

func (p *proc) wait(t *testing.T, what string, n int, d time.Duration, match func(Event) bool) []Event {
	t.Helper()
	for end := time.Now().Add(d); ; time.Sleep(100 * time.Millisecond) {
		if got := p.find(match); len(got) >= n {
			return got
		}
		if time.Now().After(end) {
			t.Fatalf("%s: no %s within %v", p.name, what, d)
		}
	}
}

func is(kind string) func(Event) bool { return func(e Event) bool { return e.Event == kind } }
func arrivedMark(m string) func(Event) bool {
	return func(e Event) bool { return e.Event == evArrived && e.Mark == m }
}

func build(t *testing.T, dir, name, pkg string) string {
	out := filepath.Join(dir, name)
	if b, err := exec.Command("go", "build", "-o", out, pkg).CombinedOutput(); err != nil {
		t.Fatalf("go build %s: %v\n%s", pkg, err, b)
	}
	return out
}

func TestTry(t *testing.T) {
	if os.Getenv(envTry) == "" {
		t.Skip("set " + envTry + "=1 in a throwaway container")
	}
	ctx, cancel := context.WithTimeout(context.Background(), tryWait)
	t.Cleanup(cancel) // first registered, so run last: after each stand-in has ended by itself
	dir := t.TempDir()
	mash := build(t, dir, "mash", "github.com/bogworks/mash/cmd/mash")
	standin := build(t, dir, "standin", ".")
	pluginDir, err := filepath.Abs("../../../plugin")
	if err != nil {
		t.Fatal(err)
	}
	ne := testenv.StartWith(t, testenv.Options{TLS: true})
	adm, err := admin.New(ne.Conn(t, ne.AdminCreds), ne.Owner, ne.AccountKey())
	if err != nil {
		t.Fatal(err)
	}
	if err := adm.Init(ctx); err != nil {
		t.Fatal(err)
	}
	var ps []*proc
	for _, name := range []string{"n001", "n002", "n003"} {
		addr, err := sap.NewAddress(ne.Owner, "g1", name)
		if err != nil {
			t.Fatal(err)
		}
		creds, user, err := ne.MintEndpoint(addr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := adm.Provision(ctx, addr, user, ne.Account, "", admin.Meta{}); err != nil {
			t.Fatal(err)
		}
		p := &proc{name: ne.Owner + ".g1." + name}
		p.cmd = exec.CommandContext(ctx, standin, "--endpoint", p.name, "--creds", creds, "--server", ne.URL,
			"--ca", ne.CAFile, "--mash", mash, "--plugin", pluginDir, "--home", filepath.Join(dir, "home-"+name))
		p.cmd.Stderr = os.Stderr
		if p.in, err = p.cmd.StdinPipe(); err != nil {
			t.Fatal(err)
		}
		out, err := p.cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := p.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			for sc := bufio.NewScanner(out); sc.Scan(); {
				t.Log(sc.Text())
				var e Event
				if json.Unmarshal(sc.Bytes(), &e) == nil {
					p.mu.Lock()
					p.events = append(p.events, e)
					p.mu.Unlock()
				}
			}
		}()
		t.Cleanup(func() {
			p.in.Close()
			<-done
			if err := p.cmd.Wait(); err != nil {
				t.Errorf("%s: %v", p.name, err)
			}
			if t.Failed() {
				b, _ := os.ReadFile(filepath.Join(dir, "home-"+name, "standin-children.log"))
				t.Logf("%s children:\n%s", p.name, b)
			}
		})
		ps = append(ps, p)
	}
	a, b, c := ps[0], ps[1], ps[2]
	send := func(from, to *proc, mark, text, kind string) {
		from.say(t, command{Op: "send", To: to.name, Mark: mark, Text: text, Kind: kind})
		e := from.wait(t, "sent "+mark, 1, answerWait, func(e Event) bool { return e.Event == evSent && e.Mark == mark })[0]
		if e.OK == nil || !*e.OK {
			t.Fatalf("send %s: %s", mark, e.Error)
		}
	}
	check := func(from, to *proc, mark, text string) Event {
		got := to.wait(t, "arrival of "+mark, 1, arrivalWait, arrivedMark(mark))[0]
		if got.From != from.name || got.Hash != bodyHash(outgoing{Mark: mark, Text: text}.body()) {
			t.Errorf("%s: from %s hash %s", mark, got.From, got.Hash)
		}
		return got
	}

	a.say(t, command{Op: "on"})
	b.say(t, command{Op: "on"})
	a.wait(t, "idle", 1, answerWait, is(evIdle))
	b.wait(t, "idle", 1, answerWait, is(evIdle))

	// c is off while mail is sent to it, a large one among them, which the hook only lists.
	long := strings.Repeat("a line of text that makes the batch large\n", 300) + "end"
	send(a, c, "w1", "waiting", "task")
	send(a, c, "w2", long, "task")
	send(b, c, "w3", "", "task")

	// A task mail to an idle session wakes it; an fyi does not.
	start := time.Now()
	send(a, b, "t1", "please do it", "task")
	check(a, b, "t1", "please do it")
	t.Logf("t1 to an idle session: arrived after %v", time.Since(start).Round(time.Second))
	if len(b.find(is(evWake))) == 0 {
		t.Error("the idle session was not woken")
	}
	b.wait(t, "idle again", 2, answerWait, is(evIdle))
	wakes := len(b.find(is(evWake)))
	send(a, b, "f1", "for your information", "fyi")
	time.Sleep(quietFor)
	if n := len(b.find(is(evWake))); n != wakes || len(b.find(arrivedMark("f1"))) != 0 {
		t.Errorf("fyi: %d wakes, arrived %v", n-wakes, b.find(arrivedMark("f1")))
	}
	// b's next turn shows it the fyi.
	b.say(t, command{Op: "prompt"})
	if e := check(a, b, "f1", "for your information"); e.Kind != record.FYI {
		t.Errorf("f1 kind %q", e.Kind)
	}

	c.say(t, command{Op: "on"})
	check(a, c, "w1", "waiting")
	check(a, c, "w2", long)
	check(b, c, "w3", "")

	c.say(t, command{Op: "off"})
	c.wait(t, "off", 1, answerWait, is(evOff))
	send(a, c, "w4", "", "task")
	c.say(t, command{Op: "on"})
	check(a, c, "w4", "")

	time.Sleep(5 * time.Second)
	for _, p := range ps {
		seen := map[string]int{}
		for _, e := range p.find(is(evArrived)) {
			seen[e.Mark]++
		}
		for m, n := range seen {
			if n != 1 {
				t.Errorf("%s: %s arrived %d times", p.name, m, n)
			}
		}
		for _, e := range p.find(is(evError)) {
			t.Errorf("%s: %s", p.name, e.Error)
		}
	}
}
