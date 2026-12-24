package testenv

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"
)

// The framer splits a protocol stream however it is cut into reads, and skips payloads (which may hold newlines).
func TestFramerSplitsAnyChunking(t *testing.T) {
	stream := "CONNECT {}\r\nPING\r\nPUB a.b 2\r\n\r\n\r\nHPUB x.y rep 4 6\r\nK:V\r\nhi\r\nSUB q 1\r\nMSG r 1 3\r\nabc\r\n"
	want := "CONNECT PING PUB:a.b HPUB:x.y SUB MSG:r"
	for step := 1; step <= len(stream); step++ {
		f := &framer{}
		var got []frame
		for i := 0; i < len(stream); i += step {
			got = append(got, f.feed([]byte(stream[i:min(i+step, len(stream))]))...)
		}
		s := ""
		for i, fr := range got {
			if i > 0 {
				s += " "
			}
			s += fr.verb
			if fr.subject != "" {
				s += ":" + fr.subject
			}
		}
		if s != want {
			t.Fatalf("chunks of %d: %q, want %q", step, s, want)
		}
	}
}

// Requests sent together are one wave; one that follows a delivered response is the next.
func TestWavesFollowResponses(t *testing.T) {
	p := &RTTProxy{sinceWave: true}
	req := func(subj string) { p.note(frame{verb: "PUB", subject: subj}, true) }
	resp := func() { p.note(frame{verb: "MSG", subject: "_INBOX.x"}, false) }
	p.note(frame{verb: "INFO"}, false)
	p.note(frame{verb: "CONNECT"}, true)
	p.note(frame{verb: "PONG"}, false)
	req("a")
	req("b")
	req("c")
	resp()
	resp()
	req("d")
	p.note(frame{verb: "MSG", subject: "agents.hb.o.dev.x"}, false) // heartbeats are not answers
	req("e")
	resp()
	req("f")
	if got := p.Waves(); got != 4 {
		t.Fatalf("%d waves, want 4 (connect, a-c, d-e, f)\n%s", got, p.Describe())
	}
}

// A reply to someone else's request is the client answering, not waiting: it neither starts a wave nor splits one,
// wherever it lands relative to the responses the real chain waits on.
func TestRepliesAreNotWaves(t *testing.T) {
	p := &RTTProxy{sinceWave: true}
	req := func(subj string) { p.note(frame{verb: "PUB", subject: subj}, true) }
	resp := func() { p.note(frame{verb: "MSG", subject: "_INBOX.x"}, false) }
	p.note(frame{verb: "CONNECT"}, true)
	resp()
	req("a")
	req("b")
	resp()                 // the loopback echo of b
	req("_INBOX.peer.zzz") // the service answering it
	resp()                 // the answer to a
	req("c")
	if got := p.Waves(); got != 3 {
		t.Fatalf("%d waves, want 3 (connect, a-b, c)\n%s", got, p.Describe())
	}
}

// A server frame that lands 1 ms after a wave began cannot answer it, whatever its type: it does not split the
// burst (#2413).
func TestFramesInsideTheRoundTripDoNotSplitABurst(t *testing.T) {
	now := time.Unix(1000, 0)
	p := &RTTProxy{sinceWave: true, oneWay: 20 * time.Millisecond, now: func() time.Time { return now }}
	req := func(subj string) { p.note(frame{verb: "PUB", subject: subj}, true) }
	p.note(frame{verb: "INFO"}, false)
	p.note(frame{verb: "CONNECT"}, true)
	now = now.Add(40 * time.Millisecond)
	p.note(frame{verb: "PONG"}, false) // the handshake's: a full round trip later
	req("a")
	now = now.Add(time.Millisecond)
	p.note(frame{verb: "PONG"}, false)
	p.note(frame{verb: "INFO"}, false)
	p.note(frame{verb: "MSG", subject: "_INBOX.x"}, false)
	req("b")
	if got := p.Waves(); got != 2 {
		t.Fatalf("%d waves, want 2 (connect, a-b)\n%s", got, p.Describe())
	}
	now = now.Add(40 * time.Millisecond)
	p.note(frame{verb: "MSG", subject: "_INBOX.x"}, false)
	req("c")
	if got := p.Waves(); got != 3 || !strings.Contains(p.Describe(), "after MSG _INBOX.x") {
		t.Fatalf("%d waves, want 3 after a MSG\n%s", got, p.Describe())
	}
}

// A command that flushes, waits for the PONG and then sends has made a real round trip: the request is a new wave.
func TestFlushThenRequestIsANewWave(t *testing.T) {
	now := time.Unix(1000, 0)
	p := &RTTProxy{sinceWave: true, oneWay: 20 * time.Millisecond, now: func() time.Time { return now }}
	req := func(subj string) { p.note(frame{verb: "PUB", subject: subj}, true) }
	p.note(frame{verb: "CONNECT"}, true)
	p.note(frame{verb: "PING"}, true)
	now = now.Add(40 * time.Millisecond)
	p.note(frame{verb: "PONG"}, false)
	req("a")
	p.note(frame{verb: "PING"}, true) // the flush
	now = now.Add(40 * time.Millisecond)
	p.note(frame{verb: "PONG"}, false) // one round trip after a
	req("b")
	if got := p.Waves(); got != 3 || !strings.Contains(p.Describe(), "after PONG): b\n") {
		t.Fatalf("%d waves, want 3 (connect, a, b)\n%s", got, p.Describe())
	}
}

// An INFO after the CONNECT announces something and answers nothing, even a round trip later.
func TestAsyncInfoIsNotAResponse(t *testing.T) {
	now := time.Unix(1000, 0)
	p := &RTTProxy{sinceWave: true, oneWay: 20 * time.Millisecond, now: func() time.Time { return now }}
	p.note(frame{verb: "INFO"}, false)
	p.note(frame{verb: "CONNECT"}, true)
	now = now.Add(100 * time.Millisecond)
	p.note(frame{verb: "INFO"}, false)
	p.note(frame{verb: "PUB", subject: "a"}, true)
	if got := p.Waves(); got != 1 {
		t.Fatalf("%d waves, want 1\n%s", got, p.Describe())
	}
}

// SUBs then a flush (what a service start does) are a request: the PING after a response starts a wave of its own,
// and the handshake's PING, pipelined with CONNECT, adds none.
func TestFlushAfterSubsIsAWave(t *testing.T) {
	now := time.Unix(1000, 0)
	p := &RTTProxy{sinceWave: true, oneWay: 20 * time.Millisecond, now: func() time.Time { return now }}
	p.note(frame{verb: "INFO"}, false)
	p.note(frame{verb: "CONNECT"}, true)
	p.note(frame{verb: "PING"}, true) // pipelined with CONNECT
	if got := p.Waves(); got != 1 {
		t.Fatalf("%d waves after the handshake, want 1\n%s", got, p.Describe())
	}
	now = now.Add(40 * time.Millisecond)
	p.note(frame{verb: "PONG"}, false)
	p.note(frame{verb: "SUB"}, true)
	p.note(frame{verb: "SUB"}, true)
	if got := p.Waves(); got != 1 {
		t.Fatalf("%d waves after SUBs, want 1 (a SUB is not a request)\n%s", got, p.Describe())
	}
	p.note(frame{verb: "PING"}, true) // the flush
	now = now.Add(40 * time.Millisecond)
	p.note(frame{verb: "PONG"}, false) // a round trip later
	p.note(frame{verb: "PUB", subject: "a"}, true)
	if got := p.Waves(); got != 3 || !strings.Contains(p.Describe(), "after PONG): PING\n") {
		t.Fatalf("%d waves, want 3 (connect, flush, a)\n%s", got, p.Describe())
	}
}

// Under HoldUntilQuiet, requests that wait for no answer are one wave however far apart they are sent, and a request
// sent on reading an answer is the next (#1854).
func TestHoldUntilQuietSharesAWaveBetweenIndependentRequests(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() { // a server that answers every PUB at once
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if strings.HasPrefix(line, "PUB ") {
				_, _ = c.Write([]byte("MSG _INBOX.x 1 0\r\n\r\n"))
			}
		}
	}()
	p := NewRTTProxy(t, "nats://"+ln.Addr().String(), time.Millisecond)
	p.HoldUntilQuiet(500 * time.Millisecond)
	c, err := net.Dial("tcp", p.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	send := func(subj string) {
		if _, err := c.Write([]byte("PUB " + subj + " 0\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
	}
	answers := bufio.NewReader(c)
	await := func() {
		for range 2 { // the MSG line and its empty payload
			if _, err := answers.ReadString('\n'); err != nil {
				t.Fatal(err)
			}
		}
	}
	send("a")
	time.Sleep(50 * time.Millisecond) // far longer than the round trip: without the hold, a's answer is in by now
	send("b")
	await()
	send("c")
	await()
	await()
	if got := p.Waves(); got != 2 {
		t.Fatalf("%d waves, want 2 (a-b, c)\n%s", got, p.Describe())
	}
}
