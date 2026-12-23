//go:build policy

package main

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/policyapply"
)

// inTime runs f and ends the test binary when f does not return: a goroutine that loops cannot be stopped, and one that
// grows memory must not run long.
func inTime(t *testing.T, f func()) {
	t.Helper()
	var start, now runtime.MemStats
	runtime.ReadMemStats(&start)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for deadline := time.Now().Add(5 * time.Second); ; {
		select {
		case <-done:
			return
		case <-tick.C:
			runtime.ReadMemStats(&now)
			if time.Now().After(deadline) || now.HeapAlloc > start.HeapAlloc+256<<20 {
				panic(t.Name() + ": did not return (wrapLine loops?)")
			}
		}
	}
}

func TestWrapLineLongWord(t *testing.T) {
	long := strings.Repeat("x", 100)
	head := strings.Repeat("a ", 30)
	for _, tc := range []struct{ name, in, want string }{
		{"first", long + " tail", long + "\n    tail"},
		{"first, indented", "  " + long + " tail", "  " + long + "\n    tail"},
		{"middle", "  one " + long + " two", "  one\n    " + long + "\n    two"},
		{"middle, two long", "  " + long + "  " + long, "  " + long + "\n    " + long},
		{"last", "  one " + long, "  one\n    " + long},
		{"last after a full line", head + long, strings.TrimSuffix(head, " ") + "\n    " + long},
		{"alone", "  " + long, "  " + long},
		{"trailing spaces", long + "  ", long + "  "},
		{"indent wider than the line", strings.Repeat(" ", 90) + "a b", strings.Repeat(" ", 90) + "a\n    b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			inTime(t, func() { got = wrapLine(tc.in) })
			if got != tc.want {
				t.Errorf("wrapLine(%q)\n got %q\nwant %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestCreateUnderPolicyWithALongServerName(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	fake := useFakeCreate(t, s)
	long := "nats-" + strings.Repeat("x", 90)
	fake.applied = []string{long}
	out := t.TempDir()
	_, file, _ := epKey(t, out, "k")
	var so, se string
	var code int
	inTime(t, func() {
		so, se, code = s.run("endpoint", "create", testenvOwnerAddr("dev", "gus"), "--out", filepath.Join(out, "a.join"),
			"--public-key", file)
	})
	if code != 0 || !strings.Contains(so, "  "+long+"\n    proved by the record it applies\n") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, so, se)
	}
}
