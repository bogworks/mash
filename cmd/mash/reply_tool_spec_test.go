package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// replyErrorCase compares a result of the reply tool with a case of its errors in spec/mash-mcp.json.
func replyErrorCase(t *testing.T, name string, r map[string]any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "spec", "mash-mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Tools []struct {
			Name   string     `json:"name"`
			Errors []specCase `json:"errors"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(b, &spec); err != nil {
		t.Fatal(err)
	}
	for _, tl := range spec.Tools {
		for _, c := range tl.Errors {
			if tl.Name == "reply" && c.Case == name {
				if got := resultText(r); r["isError"] != true || got != c.Text {
					t.Errorf("%s: isError %v, text %q, want %q", name, r["isError"], got, c.Text)
				}
				return
			}
		}
	}
	t.Errorf("spec/mash-mcp.json reply has no case %q", name)
}

// livePrompt has b prompt the session s of endpoint a, and returns the request id and what the command ends with.
func livePrompt(t *testing.T, w *world, s *session) (string, <-chan ran) {
	t.Helper()
	s.initialize(t)
	s.tools(t)
	for end := time.Now().Add(testWait); ; time.Sleep(100 * time.Millisecond) {
		if out, _ := w.cli(t, "b", "who"); whoShows(out, tTo("a"), "online") {
			break
		}
		if time.Now().After(end) {
			t.Fatal("a never came online")
		}
	}
	done := make(chan ran, 1)
	go func() {
		var stdout, stderr outBuf
		code := run([]string{"prompt", tTo("a"), "hello"}, envFrom(w.env["b"]), strings.NewReader(""), &stdout, &stderr)
		done <- ran{code: code, out: stdout.String(), errs: withoutPlainWarning(stderr.String())}
	}()
	meta := s.await(t, testWait, isChannel)["params"].(map[string]any)["meta"].(map[string]any)
	return meta["request_id"].(string), done
}

func promptEnd(t *testing.T, done <-chan ran) ran {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(testWait):
		t.Fatal("the prompt did not end")
		return ran{}
	}
}

// A part of the answer goes with serve's connection: the reply tool says so for that part and for the end, and mash
// prompt says it on the asker's side, each in the specification's words.
func TestLostAnswerPartMatchesSpec(t *testing.T) {
	w := newWorld(t, "a", "b")
	proxy := newBreakable(t, w.env["a"]["MASH_SERVER"])
	w.env["a"]["MASH_SERVER"] = proxy.url
	s := startServe(t, w.env["a"])
	id, done := livePrompt(t, w, s)
	proxy.swallow("LOSTPART")
	replyErrorCase(t, "A part could not be confirmed as sent",
		s.call(t, 41, "reply", `{"request_id":"`+id+`","text":"LOSTPART","done":false}`))
	replyErrorCase(t, "The end of the answer could not be confirmed as sent",
		s.call(t, 42, "reply", `{"request_id":"`+id+`","text":"the rest"}`))
	proxy.setDown(false) // the last part and the end were kept while cut off
	c, ok := specCases(t, "prompt")["The answering side could not confirm its answer"]
	if !ok {
		t.Fatal("spec/mash.json has no case for an answer that was not confirmed")
	}
	r := promptEnd(t, done)
	if r.out != "the rest" { // the last part arrives; the lost one does not
		t.Errorf("the asker got %q", r.out)
	}
	r.out = "" // checked above; the case is about standard error
	c.check(t, r)
}

// An answer over the server's message size is an error of the reply tool, in the specification's words, and a shorter
// one can follow.
func TestOversizeAnswerMatchesSpec(t *testing.T) {
	w := newWorld(t, "a", "b")
	s := startServe(t, w.env["a"])
	id, done := livePrompt(t, w, s)
	replyErrorCase(t, "The answer is over the server's message size",
		s.call(t, 43, "reply", `{"request_id":"`+id+`","text":"`+strings.Repeat("x", 2<<20)+`"}`))
	if r := s.call(t, 44, "reply", `{"request_id":"`+id+`","text":"short"}`); r["isError"] == true {
		t.Fatalf("the shorter answer: %v", r)
	}
	if r := promptEnd(t, done); r.code != 0 || r.out != "short\n" {
		t.Errorf("exit %d, stdout %q, stderr %q", r.code, r.out, r.errs)
	}
}

// The server takes nothing any more on a connection that stays up: the reply tool says that the prompt has ended
// without a confirmed end, in the specification's words.
func TestUnconfirmedEndMatchesSpec(t *testing.T) {
	w := newWorld(t, "a", "b")
	proxy := newBreakable(t, w.env["a"]["MASH_SERVER"])
	w.env["a"]["MASH_SERVER"] = proxy.url
	s := startServe(t, w.env["a"])
	id, _ := livePrompt(t, w, s) // the asker waits for its own time limit, which the test does not
	proxy.stall()
	replyErrorCase(t, "The answer ended without a confirmed end",
		s.call(t, 45, "reply", `{"request_id":"`+id+`","text":"all of it"}`))
}

// The last part fills what the client keeps while cut off, so the end after it cannot be sent: the reply tool says so
// in the specification's words.
func TestUnsentEndMatchesSpec(t *testing.T) {
	w := newWorld(t, "a", "b")
	proxy := newBreakable(t, w.env["a"]["MASH_SERVER"])
	w.env["a"]["MASH_SERVER"] = proxy.url
	s := startServe(t, w.env["a"])
	id, _ := livePrompt(t, w, s) // as above, the asker is not waited for
	proxy.setDown(true)
	// Ten parts of 800,000 bytes are under the client's 8 MiB; the eleventh goes over it.
	part := `{"request_id":"` + id + `","text":"` + strings.Repeat("x", 800_000) + `","done":`
	for i := range 10 {
		if r := s.call(t, 50+i, "reply", part+`false}`); r["isError"] == true {
			t.Fatalf("part %d: %v", i, resultText(r))
		}
	}
	replyErrorCase(t, "The end of the answer was not sent", s.call(t, 60, "reply", part+`true}`))
}

// A reply without text is refused and the prompt stays open (#3243); an empty text given on purpose ends it as before.
func TestReplyWithoutTextMatchesSpec(t *testing.T) {
	w := newWorld(t, "a", "b")
	s := startServe(t, w.env["a"])
	id, done := livePrompt(t, w, s)
	replyErrorCase(t, "No text", s.call(t, 70, "reply", `{"request_id":"`+id+`"}`))
	replyErrorCase(t, "No text", s.call(t, 71, "reply", `{"request_id":"`+id+`","text":null,"done":true}`))
	if r := s.call(t, 72, "reply", `{"request_id":"`+id+`","text":"noon"}`); r["isError"] == true {
		t.Fatalf("the answer after a refused call: %v", r)
	}
	if r := promptEnd(t, done); r.code != 0 || r.out != "noon\n" {
		t.Errorf("the prompt ended %d with %q %q", r.code, r.out, r.errs)
	}
}

// text is read by its exact name (#3243): a key that differs only in case neither stands in for it nor overrides it.
func TestReplyTextKeyIsExact(t *testing.T) {
	w := newWorld(t, "a", "b")
	s := startServe(t, w.env["a"])
	id, done := livePrompt(t, w, s)
	replyErrorCase(t, "No text", s.call(t, 74, "reply", `{"request_id":"`+id+`","text":null,"Text":""}`))
	replyErrorCase(t, "No text", s.call(t, 75, "reply", `{"request_id":"`+id+`","TEXT":"no"}`))
	if r := s.call(t, 76, "reply", `{"request_id":"`+id+`","text":"noon","Text":"no"}`); r["isError"] == true {
		t.Fatalf("the answer after a refused call: %v", r)
	}
	if r := promptEnd(t, done); r.code != 0 || r.out != "noon\n" {
		t.Errorf("the prompt ended %d with %q %q", r.code, r.out, r.errs)
	}
}

// A text that is not a string is refused by its argument's name, as the other tools word it, and the prompt stays open.
func TestReplyTextOfTheWrongTypeIsNamed(t *testing.T) {
	w := newWorld(t, "a", "b")
	s := startServe(t, w.env["a"])
	id, done := livePrompt(t, w, s)
	r := s.call(t, 77, "reply", `{"request_id":"`+id+`","text":5}`)
	if got, want := resultText(r), "error: text has the wrong type: want string"; r["isError"] != true || got != want {
		t.Errorf("isError %v, text %q, want %q", r["isError"], got, want)
	}
	if r := s.call(t, 78, "reply", `{"request_id":"`+id+`","text":"noon"}`); r["isError"] == true {
		t.Fatalf("the answer after a refused call: %v", r)
	}
	if r := promptEnd(t, done); r.code != 0 || r.out != "noon\n" {
		t.Errorf("the prompt ended %d with %q %q", r.code, r.out, r.errs)
	}
}

func TestReplyEmptyTextStillAnswers(t *testing.T) {
	w := newWorld(t, "a", "b")
	s := startServe(t, w.env["a"])
	id, done := livePrompt(t, w, s)
	if r := s.call(t, 73, "reply", `{"request_id":"`+id+`","text":""}`); r["isError"] == true {
		t.Fatalf("an empty answer: %v", r)
	}
	if r := promptEnd(t, done); r.code != 0 || r.out != "\n" {
		t.Errorf("the prompt ended %d with %q %q", r.code, r.out, r.errs)
	}
}
