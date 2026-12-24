package main

import (
	"fmt"
	"testing"
	"time"
)

// maxServeStartWaves is what `mash serve` may spend, after it has connected, before it is running and ready: the
// lease held, the service registered, the inbox consumer pulling. Research's budget for a slow link.
// It counts the service's flush (SUBs, then a PING and its PONG) as the wave it is; the proxy did not count it before
// #2417, and the real figure is 8, not 7. That is a start with no takeover pending, where the service starts before
// the consumer runs; under a takeover the two run concurrently.
const maxServeStartWaves = 8

// consumerPull is the subject of the inbox consumer's first pull request: the last thing startup does.
const consumerPull = "$JS.API.CONSUMER.MSG.NEXT."

// serveStartQuiet is how long the proxy waits for serve to stop sending before it answers (testenv.HoldUntilQuiet): the
// longest gap between two independent requests of the start that does not count as a round trip. Serve's spool work
// comes between two of them (#1854). It is well under the shortest timeout on the start, the 2 s of the lease bucket
// warning, so a start that waited for that read would still be answered, and counted.
const serveStartQuiet = time.Second

// Serve's startup costs a bounded number of dependent round trips that does not grow with the directory. A wave is
// what serve sends before it needs another answer, not what it happens to send before one arrives.
func TestServeStartupRoundTrips(t *testing.T) {
	waves := map[int]int{}
	for _, n := range []int{10, 40} {
		t.Run(fmt.Sprintf("N=%d", n), func(t *testing.T) {
			w, desc := measureServeStartWaves(t, n)
			waves[n] = w
			t.Logf("serve startup over %d directory records: %d waves after connect\n%s", n, w-1, desc)
			if w-1 > maxServeStartWaves {
				t.Errorf("serve startup took %d waves after connect, want at most %d\n%s", w-1, maxServeStartWaves, desc)
			}
		})
	}
	if waves[10] != waves[40] {
		t.Errorf("serve startup took %d waves at 10 directory records but %d at 40: the cost grows with the directory", waves[10], waves[40])
	}
}

// measureServeStartWaves starts a fresh world and serve over n directory records and returns the waves the proxy
// counted through the inbox consumer's first pull, with the proxy's description of them.
func measureServeStartWaves(t *testing.T, n int) (int, string) {
	t.Helper()
	r := newRTTWorld(t, n)
	env := map[string]string{}
	for k, v := range r.env["peer1"] { // an endpoint no session is serving
		env[k] = v
	}
	env["MASH_SERVER"] = r.px.URL()
	r.px.HoldUntilQuiet(serveStartQuiet)
	r.px.Reset()
	s := startServe(t, env)
	s.initialize(t)
	if got := len(s.tools(t)); got < 5 {
		t.Fatalf("tools/list: %d tools", got)
	}
	eventually(t, testWait, "the inbox consumer pulling", func() bool {
		_, ok := r.px.WavesThrough(consumerPull)
		return ok
	})
	if out := resultText(s.call(t, 3, "who", `{}`)); out == "" {
		t.Fatal("who answered nothing")
	}
	w, _ := r.px.WavesThrough(consumerPull)
	return w, r.px.Describe()
}
