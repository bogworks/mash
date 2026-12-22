package main

import (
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
