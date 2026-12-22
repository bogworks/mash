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

// An address argument with a user and password is refused without being quoted (#2665): by send, who and prompt, in
// text and with --json, and by the send and who tools.
func TestAddressArgumentNeverPrintsAPassword(t *testing.T) {
	const password = "FAKE-not-a-real-password"
	w := newWorld(t, "a", "b")
	s := startServe(t, w.env["a"])
	s.initialize(t)
	id := 100
	for _, v := range []string{"user:" + password + "@host:4222", "user:" + password + "@nats.example.com:4222"} {
		for _, args := range [][]string{{"send", v, "hi"}, {"who", v}, {"prompt", v, "hi"}} {
			forms := [][]string{args}
			if args[0] != "prompt" { // prompt has no --json form
				forms = append(forms, append([]string{"--json"}, args...))
			}
			for _, a := range forms {
				out, errs, code := runSplit(t, w, "a", a...)
				if code != 2 || strings.Contains(out+errs, password) {
					t.Errorf("%v: exit %d, stdout %q, stderr %q", a, code, out, errs)
				}
			}
		}
		for _, c := range []struct{ tool, args string }{
			{"send", `{"address":"` + v + `","message":"hi"}`},
			{"who", `{"prefix":"` + v + `"}`},
		} {
			id++
			r := s.call(t, id, c.tool, c.args)
			b, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			if r["isError"] != true || strings.Contains(string(b), password) {
				t.Errorf("%s tool: %s", c.tool, b)
			}
		}
	}
}
