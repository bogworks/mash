package cmds_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/cmdcore/cmds"
)

func withWakes(n int, last string) *fakeHealth {
	f := inSessionWith(nil)
	f.rep.Session.ChannelWrites = &n
	if last != "" {
		f.rep.Session.LastChannelWrite = &last
	}
	return f
}

// --detail says how many channel wakes serve wrote, in plain words and under 80 columns; the usual answer does not.
func TestStatusDetailChannelWakesLine(t *testing.T) {
	_, out, _ := runStatus(withWakes(12, "2026-12-21T20:28:41Z"), cliframe.Global{Detail: true})
	const want = "channel wakes sent: 12, last 2026-12-21 20:28 UTC\n"
	if !strings.Contains(out, "storage:        ok\n"+want+"refused:") {
		t.Errorf("detail: %q", out)
	}
	_, out, _ = runStatus(withWakes(0, ""), cliframe.Global{Detail: true})
	if !strings.Contains(out, "channel wakes sent: none since this session started\n") {
		t.Errorf("zero: %q", out)
	}
	for _, l := range strings.Split(out, "\n") {
		if len(l) >= 80 {
			t.Errorf("line of %d columns: %q", len(l), l)
		}
	}
	_, out, _ = runStatus(withWakes(12, "2026-12-21T20:28:41Z"), cliframe.Global{})
	if strings.Contains(out, "channel") {
		t.Errorf("the usual answer shows it: %q", out)
	}
}

func TestStatusDetailJSONChannelWrites(t *testing.T) {
	_, js, _ := runStatus(withWakes(12, "2026-12-21T20:28:41Z"), cliframe.Global{JSON: true, Detail: true})
	if !strings.Contains(js, `"storage":"ok","channel_writes":12,"last_channel_write":"2026-12-21T20:28:41Z","channel_note":null`) {
		t.Errorf("json %s", js)
	}
	_, js, _ = runStatus(withWakes(0, ""), cliframe.Global{JSON: true, Detail: true})
	if !strings.Contains(js, `"storage":"ok","channel_writes":0,"last_channel_write":null,"channel_note":null`) {
		t.Errorf("zero json %s", js)
	}
	_, js, _ = runStatus(withWakes(12, "2026-12-21T20:28:41Z"), cliframe.Global{JSON: true})
	if strings.Contains(js, "channel_writes") {
		t.Errorf("the usual object has it: %s", js)
	}
}

// doctor's channel row is informational: it follows the delivery row and is never a warning or a problem.
func TestDoctorChannelRowIsInformational(t *testing.T) {
	f := withWakes(12, "2026-12-21T20:28:41Z")
	f.rep.Checks = []cmds.HealthCheck{ok("config", ""), ok("creds", ""), ok("server", "tls://myserver:4222"), ok("sign-in", ""), ok("delivery", ""), ok("refused", "no mail was refused")}
	code, out, _ := runDoctor(f, cliframe.Global{})
	if code != 0 || !strings.Contains(out, "delivery  ok\nchannel   ok    wakes sent: 12, last 2026-12-21 20:28 UTC\nrefused") || !strings.HasSuffix(strings.TrimSpace(out), "No problems.") {
		t.Errorf("%d %q", code, out)
	}
	f = withWakes(0, "")
	f.rep.Checks = []cmds.HealthCheck{ok("config", ""), ok("creds", ""), ok("server", "tls://myserver:4222"), ok("sign-in", ""), ok("delivery", "")}
	code, out, _ = runDoctor(f, cliframe.Global{})
	if code != 0 || !strings.Contains(out, "channel   ok    wakes sent: none since this session started\n") {
		t.Errorf("zero: %d %q", code, out)
	}
	// a session whose state is known shows the row even when sign-in failed
	f = withWakes(0, "")
	f.rep.Checks = []cmds.HealthCheck{ok("config", ""), ok("creds", ""), ok("server", "tls://myserver:4222"),
		{Name: "sign-in", State: cmds.CheckFail, Detail: "the server refused these credentials"}, {Name: "delivery", State: cmds.CheckSkip, Detail: "needs sign-in"}}
	code, out, _ = runDoctor(f, cliframe.Global{})
	if !strings.Contains(out, "channel   ok    wakes sent: none since this session started\n") || code == 0 {
		t.Errorf("failed sign-in: %d %q", code, out)
	}
}

// With no hook since the last wake, --detail says so on the next two lines and doctor under the channel row, in the same
// words as channel_note, within 80 columns; the row stays ok and doctor's exit unchanged.
func TestChannelNoteNoHookSinceWake(t *testing.T) {
	const check = "no hook has run since; check the channel flag and the sign-in in /status"
	const see = `see "An idle session is not woken" in docs/troubleshooting.md`
	const note = check + "; " + see
	noted := func() *fakeHealth {
		f := withWakes(12, "2026-12-21T20:28:41Z")
		n := cmds.ChannelNoteNoHook
		f.rep.Session.ChannelNote = &n
		f.rep.Checks = []cmds.HealthCheck{ok("config", ""), ok("creds", ""), ok("server", "tls://myserver:4222"), ok("sign-in", ""), ok("delivery", "")}
		return f
	}
	short := func(out string) {
		t.Helper()
		for _, l := range strings.Split(out, "\n") {
			if len(l) > 80 {
				t.Errorf("line of %d columns: %q", len(l), l)
			}
		}
	}
	_, out, _ := runStatus(noted(), cliframe.Global{Detail: true})
	if !strings.Contains(out, "channel wakes sent: 12, last 2026-12-21 20:28 UTC\n"+check+"\n"+see+"\nrefused:") {
		t.Errorf("detail: %q", out)
	}
	short(out)
	_, js, _ := runStatus(noted(), cliframe.Global{JSON: true, Detail: true})
	if !strings.Contains(js, `"channel_note":`+quoted(note)) {
		t.Errorf("json: %s", js)
	}
	code, out, _ := runDoctor(noted(), cliframe.Global{})
	want := "channel   ok    wakes sent: 12, last 2026-12-21 20:28 UTC\n                no hook has run since;\n                check the channel flag and the sign-in in /status\n                " + see + "\n"
	if code != 0 || !strings.Contains(out, want) || !strings.HasSuffix(strings.TrimSpace(out), "No problems.") {
		t.Errorf("doctor: %d %q", code, out)
	}
	short(out)
	_, js, _ = runDoctor(noted(), cliframe.Global{JSON: true})
	if !strings.Contains(js, "UTC; "+strings.Trim(quoted(note), `"`)+`"`) {
		t.Errorf("doctor json: %s", js)
	}
}

// A record from a serve that did not count (no channel_writes) gives no line and no row, and null JSON fields.
func TestChannelWakesUnknownIsNull(t *testing.T) {
	f := inSessionWith(nil)
	f.rep.Session.ChannelWrites = nil
	_, out, _ := runStatus(f, cliframe.Global{Detail: true})
	if strings.Contains(out, "channel") || !strings.Contains(out, "storage:        ok\nrefused:") {
		t.Errorf("detail: %q", out)
	}
	_, js, _ := runStatus(f, cliframe.Global{JSON: true, Detail: true})
	if !strings.Contains(js, `"channel_writes":null,"last_channel_write":null,"channel_note":null`) {
		t.Errorf("json: %s", js)
	}
	f.rep.Checks = []cmds.HealthCheck{ok("config", ""), ok("creds", ""), ok("server", "tls://myserver:4222"), ok("sign-in", ""), ok("delivery", "")}
	if _, out, _ = runDoctor(f, cliframe.Global{}); strings.Contains(out, "channel") {
		t.Errorf("doctor: %q", out)
	}
}

// quoted is s as a JSON string.
func quoted(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
