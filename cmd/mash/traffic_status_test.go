package main

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
)

var trafficRow = regexp.MustCompile(`(?m)^traffic:        [0-9.]+[KMG]? messages?, (under 1 KB|[0-9.]+ [KMG]B) in the last (minute|[0-9]+ min|hour)$`)

// A session's status tool and mash status at its shell both show the traffic of the session's own connection, and a shell
// with no session shows none.
func TestStatusDetailShowsTheSessionsTraffic(t *testing.T) {
	w := newWorld(t, "a", "b")
	if out, _ := w.cli(t, "a", "status", "--detail"); strings.Contains(out, "traffic") {
		t.Fatalf("shell with no session: %s", out)
	}
	w.env["a"]["MASH_SPOOL_FROM_START"] = "1"
	s := startServe(t, w.env["a"])
	s.initialize(t)
	waitStoredScan(t, w.env["a"])

	// the tool answers from the connection's counters, which the first sample already made readable
	var tool string
	eventually(t, 10*time.Second, "the tool shows traffic", func() bool {
		tool = resultText(s.call(t, 40, "status", `{"detail":true}`))
		return trafficRow.MatchString(tool)
	})

	// the shell reads what the serve recorded
	var out string
	eventually(t, 10*time.Second, "the shell shows traffic", func() bool {
		out, _ = w.cli(t, "a", "status", "--detail")
		return trafficRow.MatchString(out)
	})
	_, js := shellSession(t, w)
	var m struct {
		Session struct {
			Traffic struct {
				LastHour map[string]uint64 `json:"last_hour"`
				WindowS  *int64            `json:"window_s"`
				Content  bool              `json:"bytes_are_messages_only"`
			} `json:"traffic"`
		} `json:"session"`
	}
	if err := json.Unmarshal([]byte(js), &m); err != nil || m.Session.Traffic.WindowS == nil || !m.Session.Traffic.Content || len(m.Session.Traffic.LastHour) != 4 {
		t.Errorf("json %s: %v", js, err)
	}
	// the one line is unchanged
	if one, _ := w.cli(t, "a", "status"); strings.Contains(one, "traffic") || strings.Count(one, "\n") != 1 {
		t.Errorf("one line: %q", one)
	}
}
