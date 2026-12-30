package drive

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/cmdcore/cmds"
	"github.com/bogworks/mash/internal/kind"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/scripts/scale/plan"
	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/rig"
)

// The session code is run here against the real stand-in program and the real plugin's files, so that the two cannot
// drift apart unseen. Only mash is made up: this test binary, started with envFakeMash, serves and hooks over a
// directory of mail.

const envFakeMash = "SCALE_FAKE_MASH" // the directory of mail

func TestMain(m *testing.M) {
	if dir := os.Getenv(envFakeMash); dir != "" {
		if err := fakeMash(dir, os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "fake mash:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type storedMail struct {
	From, Kind, Body string
}

func stored(box string, n int) (storedMail, bool) {
	var m storedMail
	b, err := os.ReadFile(filepath.Join(box, strconv.Itoa(n)+".json"))
	return m, err == nil && json.Unmarshal(b, &m) == nil
}

func shown(box string, n int) string { return filepath.Join(box, strconv.Itoa(n)+".shown") }

// create makes a file that must not be there yet.
func create(path string) bool {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false
	}
	return f.Close() == nil
}

func fakeMash(dir string, args []string) error {
	me := os.Getenv("MASH_ENDPOINT")
	box := filepath.Join(dir, me)
	switch {
	case len(args) == 1 && args[0] == "serve":
		return fakeServeMCP(dir, me)
	case len(args) == 1 && args[0] == "hook":
		var mail []render.Mail
		for n := 1; ; n++ {
			m, ok := stored(box, n)
			if !ok {
				break
			}
			if create(shown(box, n)) {
				mail = append(mail, render.Mail{Seq: uint64(n), From: m.From, Trust: sap.TrustVerified, Body: []byte(m.Body),
					Kind: kind.Kind(m.Kind)})
			}
		}
		if len(mail) == 0 {
			return nil
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"hookSpecificOutput": map[string]string{
			"additionalContext": "mash mail\n" + render.HookBatch(me, "alice", mail, 10, 10000)}})
	}
	return fmt.Errorf("unexpected arguments %q", args)
}

// put stores a mail unless its id was stored before.
func put(dir, to, id string, m storedMail) error {
	box := filepath.Join(dir, to)
	if err := os.MkdirAll(box, 0o700); err != nil {
		return err
	}
	if id != "" && !create(filepath.Join(box, "id-"+id)) {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := filepath.Join(box, "new-"+m.From)
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	for n := 1; ; n++ {
		err := os.Link(tmp, filepath.Join(box, strconv.Itoa(n)+".json"))
		if !errors.Is(err, os.ErrExist) {
			return err
		}
	}
}

func fakeServeMCP(dir, me string) error {
	box := filepath.Join(dir, me)
	var mu sync.Mutex
	out := json.NewEncoder(os.Stdout)
	write := func(v map[string]any) error {
		v["jsonrpc"] = "2.0"
		mu.Lock()
		defer mu.Unlock()
		return out.Encode(v)
	}
	go func() { // the channel event of each mail that wakes and was not yet shown
		told := map[int]bool{}
		for ; ; time.Sleep(20 * time.Millisecond) {
			for n := 1; ; n++ {
				m, ok := stored(box, n)
				if !ok {
					break
				}
				if _, err := os.Stat(shown(box, n)); err != nil && !told[n] && m.Kind == string(record.Task) {
					told[n] = true
					_ = write(map[string]any{"method": "notifications/claude/channel",
						"params": map[string]any{"content": "mail", "meta": map[string]any{"seqs": strconv.Itoa(n)}}})
				}
			}
		}
	}()
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 1<<20)
	for in.Scan() {
		var q struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string `json:"name"`
				Arguments struct {
					Address, Message, Kind, ID string
					Number                     int
				} `json:"arguments"`
			} `json:"params"`
		}
		if err := json.Unmarshal(in.Bytes(), &q); err != nil {
			return err
		}
		if q.ID == nil {
			continue
		}
		var text string
		a := q.Params.Arguments
		switch q.Params.Name {
		case "status":
			text = me + ": ready, online\n" + cmds.MailArrives
		case "send":
			if err := put(dir, a.Address, a.ID, storedMail{From: me, Kind: a.Kind, Body: a.Message}); err != nil {
				return err
			}
			text = "Mail sent"
		case "read":
			m, _ := stored(box, a.Number)
			create(shown(box, a.Number))
			text = fmt.Sprintf("number:   %d\nfrom:     %s\ntrust:    verified\nkind:     %s\n\n%s", a.Number, m.From, m.Kind,
				render.Quote([]byte(m.Body)))
		}
		if err := write(map[string]any{"id": *q.ID, "result": map[string]any{
			"content": []map[string]string{{"type": "text", "text": text}}}}); err != nil {
			return err
		}
	}
	return in.Err()
}

// localExec runs a machine's command here, with the machine's paths changed for local ones.
type localExec struct{ paths *strings.Replacer }

func (x localExec) Exec(ctx context.Context, _ int, c rig.Command) (int, error) {
	args := make([]string, len(c.Args))
	for i, a := range c.Args {
		args[i] = x.paths.Replace(a)
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = c.Stdin, c.Stdout, c.Stderr, time.Second
	if err := cmd.Run(); err != nil {
		return -1, err
	}
	return 0, nil
}

type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestRealStandIn(t *testing.T) {
	dir := t.TempDir()
	standin := filepath.Join(dir, "standin")
	if out, err := exec.Command("go", "build", "-o", standin, "../standin").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pluginDir, err := filepath.Abs("../../../plugin")
	if err != nil {
		t.Fatal(err)
	}
	mash := filepath.Join(dir, "mash")
	script := fmt.Sprintf("#!/bin/sh\n%s='%s' GORACE=atexit_sleep_ms=0 exec '%s' \"$@\"\n", envFakeMash,
		filepath.Join(dir, "mail"), self)
	if err := os.WriteFile(mash, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	x := localExec{strings.NewReplacer(rig.StandInPath, standin, rig.BinDir+"/mash", mash, PluginDir, pluginDir,
		rig.HomeDir, filepath.Join(dir, "home"))}

	a, b := "alice.g1.n001", "alice.g2.n002"
	p := plan.Plan{Endpoints: []record.Endpoint{{Address: a, Machine: 1}, {Address: b, Machine: 1}}}
	ledger, err := record.OpenWriter(filepath.Join(dir, "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ledger.Close() }()
	log := &lockedBuffer{}
	r := newRun(p, nil, nil, log, ledger, time.Now())
	r.abort = func(err error) { t.Error(err) }

	reports := map[string]chan Report{}
	for _, e := range p.Endpoints {
		ch := make(chan Report, 100)
		reports[e.Address] = ch
		s, err := NewStandIn(x, "tls://server:4222", log).Start(t.Context(), e,
			func(rep Report) { r.report(e.Address, rep); ch <- rep },
			func(err error) { t.Error(err) })
		if err != nil {
			t.Fatal(err)
		}
		r.sessions[e.Address].s = s
		defer s.Close()
	}
	// next is the session's next events, which must be these and no others.
	next := func(who string, want ...What) []Report {
		t.Helper()
		var got []Report
		var names []What
		for range want {
			select {
			case rep := <-reports[who]:
				got, names = append(got, rep), append(names, rep.What)
			case <-time.After(30 * time.Second):
				t.Fatalf("%s: got %v %+v, want %v\n%s", who, names, got, want, log)
			}
		}
		if !slices.Equal(names, want) {
			t.Fatalf("%s: got %v %+v, want %v\n%s", who, names, got, want, log)
		}
		return got
	}
	sessionA, sessionB := r.sessions[a].s, r.sessions[b].s
	for _, who := range []string{a, b} {
		r.sessions[who].s.On()
		next(who, SessionOn, TurnEnded)
	}
	send := func(mark string, k record.Kind) Report {
		t.Helper()
		r.issue(plan.Send{Send: record.Send{Mark: mark, From: a, To: b, Kind: k}})
		sent := next(a, SentMail, TurnEnded)[0]
		if !sent.OK || sent.Mark != mark || sent.To != b || sent.Kind != string(k) ||
			sent.Hash != record.BodySHA256(mark+"\n"+plan.Body(mark)) {
			t.Fatalf("sent %+v", sent)
		}
		return sent
	}
	check := func(got, sent Report, order int, via record.How) {
		t.Helper()
		if got.Mark != sent.Mark || got.From != a || got.Hash != sent.Hash || got.Kind != sent.Kind || got.Order != order ||
			got.Via != string(via) || got.At.IsZero() {
			t.Errorf("arrived %+v", got)
		}
	}

	task := send(record.Mark(1), record.Task)
	check(next(b, Woken, Arrived, TurnEnded)[1], task, 1, record.ByHook)

	fyi := send(record.Mark(2), record.FYI)
	sessionB.Prompt()
	check(next(b, Arrived, TurnEnded)[0], fyi, 2, record.ByHook)

	send(record.Mark(1), record.Task) // the same id: stored once
	sessionB.Prompt()
	next(b, TurnEnded)

	// Too large to be shown by the hook: listed, then read.
	long := strings.Repeat("large ", 3000)
	sessionA.Send(b, record.Mark(3), long, record.Task)
	large := next(a, SentMail, TurnEnded)[0]
	check(next(b, Woken, Arrived, TurnEnded)[1], large, 3, record.ByRead)

	sessionB.Off()
	next(b, SessionOff)
	sessionB.Prompt()
	next(b, Trouble)
	sessionB.Send(a, record.Mark(4), "from a session that is off", record.Task)
	if off := next(b, SentMail)[0]; off.OK || off.Error == "" || off.Mark != record.Mark(4) {
		t.Errorf("sent while off %+v", off)
	}
}
