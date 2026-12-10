package main

import (
	"encoding/json"
	"reflect"
	"testing"
)

// mash inbox --after 0 starts at the oldest message; with no --after the newest are listed; --after N lists the
// first messages above N (#2474).
func TestInboxAfterZeroStartsAtTheOldest(t *testing.T) {
	w := newWorld(t, "a", "b")
	for range 5 {
		if out, code := w.cli(t, "b", "send", tTo("a"), "--kind", "fyi", "ordinary"); code != 0 {
			t.Fatalf("send: %d %q", code, out)
		}
	}
	for _, c := range []struct {
		args []string
		want []int
	}{
		{[]string{"--limit", "2", "--after", "0"}, []int{1, 2}},
		{[]string{"--limit", "2"}, []int{4, 5}},
		{[]string{"--limit", "2", "--after", "2"}, []int{3, 4}},
	} {
		out, errs, code := w.cliSplit(t, "a", append([]string{"inbox", "--json"}, c.args...)...)
		if code != 0 {
			t.Fatalf("inbox %v: %d %q %q", c.args, code, out, errs)
		}
		var r struct {
			Messages []struct {
				Number int `json:"number"`
			} `json:"messages"`
		}
		if err := json.Unmarshal([]byte(out), &r); err != nil {
			t.Fatalf("inbox %v: %v: %q", c.args, err, out)
		}
		var got []int
		for _, m := range r.Messages {
			got = append(got, m.Number)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("inbox %v: listed %v, want %v", c.args, got, c.want)
		}
	}
}
