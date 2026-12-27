package main

import "testing"

// With a call_timeout under the 2 s that mash prompt looks for its recipient, a look that call_timeout ended is said to
// have run out of time: it does not show that the recipient is not online.
func TestPromptCallTimeoutDuringDiscoveryIsSaid(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	peer := w.e.Conn(t, w.e.AdminCreds)
	// a subscriber that never answers: discovery waits until something ends it
	if _, err := peer.SubscribeSync("$SRV.INFO.agents"); err != nil {
		t.Fatal(err)
	}
	if err := peer.Flush(); err != nil {
		t.Fatal(err)
	}
	w.env["alpha"]["MASH_CALL_TIMEOUT"] = "1s"
	stdout, stderr, code := w.cliSplit(t, "alpha", "prompt", tTo("beta"), "hello")
	specCases(t, "prompt")["call_timeout runs out while it looks for the recipient"].check(t,
		ran{code: code, out: stdout, errs: stderr})
}
