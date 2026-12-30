package drive

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
)

// The fake mesh: a server, machines and sessions that behave as mash is meant to, with faults for a test to plant.
type mesh struct {
	mu       sync.Mutex
	profile  record.Profile
	cut      int
	down     bool
	starts   int
	sessions map[string]*fakeSession
	kinds    []string // what was done to the machines and the server, in order

	back      time.Duration // how long after its start the server still refuses sends
	startedAt time.Time
	slow      time.Duration // how long a send to the stopped server waits for its refusal
	early     []string      // marks still unanswered when the server was started
	unsure    bool          // a server that does not answer leaves the sender unsure, as a timed-out send does
	waiting   map[string]bool

	lose        string // mark of a mail the server takes and never hands over
	noPrompt    bool   // the stand-in does not know "prompt"
	dies        bool   // one session ends by itself, and is back at once: no check sees it
	cutUnlisted bool   // mash who never shows the cut machine offline

	stuck   string            // the address of a session that never comes up
	onTakes time.Duration     // how long a session takes to come up
	started []record.Endpoint // in the order of the starts
	onAt    []int             // how many sessions were on at each start
}

type fakeMail struct {
	from, body string
	kind       record.Kind
}

type fakeSession struct {
	m       *mesh
	e       record.Endpoint
	report  func(Report)
	work    chan func()
	done    chan struct{}
	on      bool // guarded by m.mu, as are pid, closed and pending
	closed  bool
	pid     int
	pending []fakeMail
	order   int // the session's goroutine only
}

func newMesh(p record.Profile) *mesh {
	return &mesh{profile: p, sessions: map[string]*fakeSession{}, waiting: map[string]bool{}}
}

func (m *mesh) Start(_ context.Context, e record.Endpoint, report func(Report), _ func(error)) (Session, error) {
	s := &fakeSession{m: m, e: e, report: report, work: make(chan func(), 10000), done: make(chan struct{})}
	m.mu.Lock()
	on := 0
	for _, x := range m.sessions {
		if x.on {
			on++
		}
	}
	m.started, m.onAt = append(m.started, e), append(m.onAt, on)
	m.sessions[e.Address] = s
	m.mu.Unlock()
	go func() {
		defer close(s.done)
		for f := range s.work {
			f()
		}
	}()
	return s, nil
}

func (s *fakeSession) say(r Report) {
	r.At = time.Now()
	s.report(r)
}

// turn shows what is waiting, if the session can be reached.
func (s *fakeSession) turn(prompted bool) bool {
	s.m.mu.Lock()
	reached := s.on && s.m.cut != s.e.Machine && !s.m.down
	task := false
	for _, x := range s.pending {
		task = task || x.kind == record.Task
	}
	var take []fakeMail
	if reached && (prompted || task) {
		take, s.pending = s.pending, nil
	}
	s.m.mu.Unlock()
	if !prompted && len(take) > 0 {
		s.say(Report{What: Woken})
	}
	for _, x := range take {
		s.order++
		s.say(Report{What: Arrived, Mark: record.FindMark(x.body), From: x.from, Hash: record.BodySHA256(x.body),
			Order: s.order, Via: string(record.ByHook), Kind: string(x.kind)})
	}
	// Nothing a session does is instant: its turn ends after what it was shown.
	time.Sleep(10 * time.Millisecond)
	return len(take) > 0
}

// silentFor is how long a send from a silenced machine takes to fail.
const silentFor = 20 * time.Second

// idleWake is how long mash serve lets mail wait before it wakes an idle session.
const idleWake = 45 * time.Second

// poke is the channel event of new mail.
func (s *fakeSession) poke() {
	time.AfterFunc(idleWake, func() {
		s.m.mu.Lock()
		defer s.m.mu.Unlock()
		if s.closed || !s.on {
			return
		}
		s.work <- func() {
			if s.turn(false) {
				s.say(Report{What: TurnEnded})
			}
		}
	})
}

func (s *fakeSession) On() {
	s.work <- func() {
		if s.e.Address == s.m.stuck {
			return
		}
		time.Sleep(s.m.onTakes)
		s.m.mu.Lock()
		s.m.starts++
		s.on, s.pid = true, s.m.starts
		s.m.mu.Unlock()
		s.say(Report{What: SessionOn})
		s.turn(true)
		s.say(Report{What: TurnEnded})
	}
}

func (s *fakeSession) Off() {
	s.work <- func() {
		time.Sleep(time.Second)
		s.m.mu.Lock()
		s.on = false
		s.m.mu.Unlock()
		s.say(Report{What: SessionOff})
	}
}

func (s *fakeSession) Prompt() {
	s.work <- func() {
		if s.m.noPrompt {
			s.say(Report{What: Trouble, Error: `unknown command "prompt"`})
			return
		}
		s.turn(true)
		s.say(Report{What: TurnEnded})
	}
}

func (s *fakeSession) Send(to, mark, text string, kind record.Kind) {
	body := mark + "\n" + text
	s.work <- func() {
		time.Sleep(100 * time.Millisecond)
		s.m.mu.Lock()
		r := Report{What: SentMail, Mark: mark, To: to, Hash: record.BodySHA256(body), OK: true}
		silenced := s.m.cut == s.e.Machine
		if !s.on || s.m.down || silenced || time.Since(s.m.startedAt) < s.m.back {
			r.OK, r.Error = false, "error: mash: send to "+to+": the server is not reachable"
			if s.m.unsure {
				r.Error = "error: mash: send to " + to + " timed out; the message may or may not have been delivered."
			}
		}
		var wait time.Duration
		if silenced {
			wait = silentFor // no answer comes, and no error until the client gives up
		}
		if s.m.down && s.m.slow > 0 {
			wait = s.m.slow
			s.m.waiting[body] = true
		}
		s.m.mu.Unlock()
		if wait > 0 {
			time.Sleep(wait)
			s.m.mu.Lock()
			delete(s.m.waiting, body)
			s.m.mu.Unlock()
		}
		s.say(r)
		if r.OK && record.FindMark(body) != s.m.lose {
			s.m.mu.Lock()
			other := s.m.sessions[to]
			other.pending = append(other.pending, fakeMail{s.e.Address, body, kind})
			s.m.mu.Unlock()
			other.poke()
		}
		s.say(Report{What: TurnEnded})
	}
}

// Close ends the session's goroutine, after what it was already given.
func (s *fakeSession) Close() {
	s.m.mu.Lock()
	s.closed = true
	s.m.mu.Unlock()
	s.work <- func() { runtime.Goexit() }
	<-s.done
}

func (m *mesh) pokeAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		s.poke()
	}
}

// did notes what was done. A fault takes a moment, as it does on real machines.
func (m *mesh) did(what string) {
	time.Sleep(time.Second)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.kinds = append(m.kinds, what)
}

func (m *mesh) SilenceNetwork(_ context.Context, n int) error {
	m.did(fmt.Sprintf("silence %d", n))
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cut = n
	return nil
}

func (m *mesh) RestoreNetwork(context.Context, int) error {
	m.did("restore")
	m.mu.Lock()
	m.cut = 0
	m.mu.Unlock()
	m.pokeAll()
	return nil
}

func (m *mesh) StopServer(context.Context) error {
	m.did("stop")
	m.mu.Lock()
	defer m.mu.Unlock()
	m.down = true
	return nil
}

func (m *mesh) StartServer(context.Context) error {
	m.did("start")
	m.mu.Lock()
	m.down, m.startedAt = false, time.Now()
	for body := range m.waiting {
		m.early = append(m.early, record.FindMark(body))
	}
	if m.dies {
		for _, s := range m.sessions {
			s.work <- func() {
				s.say(Report{What: SessionOff})
				s.say(Report{What: SessionOn})
				s.say(Report{What: TurnEnded})
			}
			break
		}
	}
	m.mu.Unlock()
	m.pokeAll()
	return nil
}

func (m *mesh) Who(context.Context) (map[string]record.State, error) {
	time.Sleep(100 * time.Millisecond)
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]record.State{}
	for a, s := range m.sessions {
		out[a] = record.Offline
		if s.on && (s.m.cut != s.e.Machine || m.cutUnlisted) {
			out[a] = record.Online
		}
	}
	return out, nil
}

func (m *mesh) Serving(context.Context) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]string{}
	for a, s := range m.sessions {
		if s.on {
			out[a] = fmt.Sprint(s.pid)
		}
	}
	return out, nil
}

func (m *mesh) stage() Stage {
	return func(ctx context.Context, dir string, fn func(context.Context, Env) error) (Outcome, error) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return Outcome{Removed: true}, err
		}
		var machines []record.Machine
		for i := range m.profile.Machines {
			machines = append(machines, record.Machine{Number: i + 1, Host: "host1"})
		}
		err := fn(ctx, Env{World: m, StandIn: m, RunID: "fake-1", Machines: machines})
		return Outcome{Removed: true}, err
	}
}

func tooWide(out *bytes.Buffer) []string {
	var wide []string
	for _, l := range strings.Split(out.String(), "\n") {
		if len([]rune(l)) > 80 {
			wide = append(wide, l)
		}
	}
	return wide
}
