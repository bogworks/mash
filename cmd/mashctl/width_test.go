package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bogworks/mash/internal/cliframe"
)

// spaced is a path with a space in it that is wide enough to pass 80 columns in a message.
const spaced = "/tmp/alice files/bob and alice share this long folder name/far.join"

func TestPathHeadlineSpacedPath(t *testing.T) {
	for _, c := range []struct{ name, msg, want string }{
		{"exists", spaced + " already exists",
			"the file already exists\n  " + spaced},
		{"appeared", spaced + " appeared while the command ran; endpoint acme.demo.bob is recorded but " + spaced + " was not written",
			"a file appeared while the command ran\n  " + spaced + "\n  endpoint acme.demo.bob is recorded but the file was not written"},
		{"reissued", spaced + " appeared while the command ran; endpoint acme.demo.alice was reissued but " + spaced + " was not written",
			"a file appeared while the command ran\n  " + spaced + "\n  endpoint acme.demo.alice was reissued but the file was not written"},
	} {
		e := pathHeadline(cliframe.Failf("%s", c.msg))
		if e.Msg != c.msg {
			t.Errorf("%s: json message changed: %q", c.name, e.Msg)
		}
		if e.Text != c.want {
			t.Errorf("%s: text %q, want %q", c.name, e.Text, c.want)
		}
	}
	// the not-a-key message as the command makes it: the remedy goes to the hint, the rest is the message
	msg := spaced + " does not hold a NATS user public key (U, then 55 base32 characters)"
	e := pathHeadline(cliframe.Failf("%s", msg))
	want := "the public key file does not hold a NATS user public key\n  " + spaced + "\n  (a public key is U, then 55 base32 characters)"
	if e.Text != want || e.Msg != msg {
		t.Errorf("not a key: text %q msg %q", e.Text, e.Msg)
	}
	// two different paths are not the appeared refusal
	odd := spaced + " appeared while the command ran; endpoint acme.demo.bob is recorded but " + spaced + "x was not written"
	if e := pathHeadline(cliframe.Failf("%s", odd)); e.Text != "" {
		t.Errorf("unequal paths got a headline: %q", e.Text)
	}
}

func TestEndpointCreateExistsSpacedPath(t *testing.T) {
	h := newFleetEnv(t)
	dir := filepath.Join(t.TempDir(), "alice files", "bob and alice share this long folder name for the test")
	file := filepath.Join(dir, "far.join")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, se, code := h.run("endpoint", "create", ad("far").String(), "--out", file)
	if code != 1 || se != "error: the file already exists "+file+"\n" {
		t.Errorf("text: %d %q", code, se)
	}
	so, se, code := h.run("endpoint", "create", ad("far2").String(), "--out", file, "--json")
	if code != 1 || se != "" || so != `{"error":"`+file+` already exists"}`+"\n" {
		t.Errorf("json: %d %q %q", code, so, se)
	}
}
