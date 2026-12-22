package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// A value with a user and password is never printed, with a scheme or without one: not as an endpoint, not as a stray
// argument, not as an unknown word, in text or with --json.
func TestMashNeverPrintsAPassword(t *testing.T) {
	const password = "FAKE-not-a-real-password"
	for _, v := range []string{"user:" + password + "@host:4222", "user:" + password + "@nats.example.com:4222"} {
		for _, c := range []struct {
			env  string
			args []string
		}{
			{"", []string{"status", "--endpoint", v}},
			{"", []string{"status", "--endpoint=" + v}},
			{v, []string{"status"}},
			{"", []string{"inbox", "--endpoint", v}},
			{v, []string{"inbox"}},
			{"", []string{"doctor", "--endpoint", v}},
			{v, []string{"doctor"}},
			{v, []string{"who"}},
			{v, []string{"status", "--detail"}},
			{"", []string{v}},
			{"", []string{"help", v}},
			{"", []string{"status", v}},
			{"", []string{"key", v}},
			{"", []string{"serve", v}},
		} {
			for _, js := range []bool{false, true} {
				args := slices.Clone(c.args)
				if js {
					if args[0] == "serve" { // serve has no --json form
						continue
					}
					args = append([]string{"--json"}, args...)
				}
				out, errs, _ := statusOut(t, map[string]string{"HOME": t.TempDir(), "MASH_ENDPOINT": c.env}, args...)
				if strings.Contains(out+errs, password) {
					t.Errorf("MASH_ENDPOINT=%q %v: password printed: stdout %q, stderr %q", c.env, args, out, errs)
				}
			}
		}
	}
}

// An address argument that may not be quoted (a password, a token shape, over 40 characters; all fake) is refused
// without being named, whole or as a correction made from it (#2665): by send, who and prompt, in text and with --json,
// and by the send and who tools.
func TestAddressArgumentNeverPrintsARefusedValue(t *testing.T) {
	const password = "FAKE-not-a-real-password"
	const notAddress = "that value is not an address; write it as owner.group.name"
	const notPrefix = "that value is not an owner, an owner.group or an address"
	w := newWorld(t, "a", "b")
	s := startServe(t, w.env["a"])
	s.initialize(t)
	id := 100
	for _, v := range []string{
		"user:" + password + "@host:4222",
		"user:" + password + "@nats.example.com:4222",
		"eyJfake_not_real", // token-shaped, and lower case and dotted it would be an address
		"acme_demonstration-group_a-fake-long-instance",
	} {
		for _, c := range []struct{ verb, msg string }{{"send", notAddress}, {"who", notPrefix}, {"prompt", notAddress}} {
			args := []string{c.verb, v}
			if c.verb != "who" {
				args = append(args, "hi")
			}
			hint := "mash " + c.verb + " --help"
			out, errs, code := runSplit(t, w, "a", args...)
			if code != 2 || out != "" || errs != "error: "+c.msg+"\nhint: "+hint+"\n" {
				t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, errs)
			}
			if c.verb == "prompt" { // prompt has no --json form
				continue
			}
			args = append([]string{"--json"}, args...)
			out, errs, code = runSplit(t, w, "a", args...)
			if code != 2 || errs != "" || out != `{"error":"`+c.msg+`","hint":"`+hint+`"}`+"\n" {
				t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, errs)
			}
		}
		for _, c := range []struct{ tool, args, msg string }{
			{"send", `{"address":"` + v + `","message":"hi"}`, notAddress},
			{"who", `{"prefix":"` + v + `"}`, notPrefix},
		} {
			id++
			r := s.call(t, id, c.tool, c.args)
			sc, _ := r["structuredContent"].(map[string]any)
			b, err := json.Marshal(r["content"])
			if err != nil {
				t.Fatal(err)
			}
			hint := "mash " + c.tool + " --help"
			text, err := json.Marshal([]map[string]string{{"text": "error: " + c.msg + "\nhint: " + hint, "type": "text"}})
			if err != nil {
				t.Fatal(err)
			}
			if r["isError"] != true || len(sc) != 2 || sc["error"] != c.msg || sc["hint"] != hint || string(b) != string(text) {
				t.Errorf("%s tool, %q: %v", c.tool, v, r)
			}
		}
	}
}
