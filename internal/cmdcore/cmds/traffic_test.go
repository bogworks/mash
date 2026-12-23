package cmds_test

import (
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/cmdcore/cmds"
)

func trafficOf(inMsgs, outMsgs, inBytes, outBytes uint64, windowS int64) *cmds.TrafficState {
	return &cmds.TrafficState{
		LastHour:             cmds.TrafficCount{InMsgs: inMsgs, OutMsgs: outMsgs, InBytes: inBytes, OutBytes: outBytes},
		WindowS:              windowS,
		BytesAreMessagesOnly: true,
	}
}

func TestTrafficLine(t *testing.T) {
	for _, c := range []struct {
		name string
		t    *cmds.TrafficState
		want string
	}{
		{"hour", trafficOf(1554, 1554, 795000, 145000, 3600), "traffic:        3.1K messages, 940 KB in the last hour"},
		{"short window", trafficOf(200, 212, 100000, 20000, 7*60), "traffic:        412 messages, 120 KB in the last 7 min"},
		{"window rounds to minutes", trafficOf(1, 1, 10, 10, 7*60+29), "traffic:        2 messages, under 1 KB in the last 7 min"},
		{"under a minute", trafficOf(1, 0, 10, 0, 20), "traffic:        1 message, under 1 KB in the last minute"},
		{"a minute short of an hour reads as the hour", trafficOf(5, 5, 2000, 2000, 3540), "traffic:        10 messages, 4 KB in the last hour"},
		{"just under that", trafficOf(5, 5, 2000, 2000, 3539), "traffic:        10 messages, 4 KB in the last 59 min"},
		{"millions and MB", trafficOf(600000, 600000, 700_000_000, 100_000_000, 3600), "traffic:        1.2M messages, 800.0 MB in the last hour"},
		{"GB", trafficOf(10, 10, 2_000_000_000, 400_000_000, 3600), "traffic:        20 messages, 2.4 GB in the last hour"},
	} {
		got := c.t.Line()
		if got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
		if len(got) >= 80 {
			t.Errorf("%s: %d columns", c.name, len(got))
		}
	}
}

func TestTrafficUnits(t *testing.T) {
	msgs := func(n uint64) string {
		s := strings.TrimPrefix(trafficOf(n, 0, 0, 0, 3600).Line(), "traffic:        ")
		return strings.TrimSuffix(s, " in the last hour")
	}
	for n, want := range map[uint64]string{
		0:         "0 messages, under 1 KB",
		1:         "1 message, under 1 KB",
		999:       "999 messages, under 1 KB",
		1000:      "1.0K messages, under 1 KB",
		3100:      "3.1K messages, under 1 KB",
		999_949:   "999.9K messages, under 1 KB",
		999_950:   "1.0M messages, under 1 KB",
		1_200_000: "1.2M messages, under 1 KB",
	} {
		if got := msgs(n); got != want {
			t.Errorf("%d messages: %q, want %q", n, got, want)
		}
	}
	bytes := func(n uint64) string {
		s := strings.TrimPrefix(trafficOf(0, 0, n, 0, 3600).Line(), "traffic:        0 messages, ")
		return strings.TrimSuffix(s, " in the last hour")
	}
	for n, want := range map[uint64]string{
		0:             "under 1 KB",
		999:           "under 1 KB",
		1000:          "1 KB",
		940_000:       "940 KB",
		999_499:       "999 KB",
		999_500:       "1.0 MB",
		2_300_000:     "2.3 MB",
		999_949_999:   "999.9 MB",
		999_950_000:   "1.0 GB",
		1_200_000_000: "1.2 GB",
	} {
		if got := bytes(n); got != want {
			t.Errorf("%d bytes: %q, want %q", n, got, want)
		}
	}
}

func inSessionWith(tr *cmds.TrafficState) *fakeHealth {
	f := report("acme.demo.bob", true, ok("config", ""), ok("creds", ""), ok("server", "tls://myserver:4222"), ok("sign-in", ""))
	none := 0
	f.rep.Session = &cmds.SessionState{HoldsEndpoint: true, Hooks: cmds.HooksRan, Storage: cmds.StorageOK, MainHook: true, Traffic: tr, ChannelWrites: &none}
	return f
}

func TestStatusDetailShowsTraffic(t *testing.T) {
	tr := trafficOf(1554, 1554, 795000, 145000, 3600)
	code, out, _ := runStatus(inSessionWith(tr), cliframe.Global{Detail: true})
	want := "acme.demo.bob: ready, online\n" + cmds.MailArrives + "\nholds endpoint: yes\nhooks:          ran\nstorage:        ok\nchannel wakes sent: none since this session started\nrefused:        none\n" +
		"traffic:        3.1K messages, 940 KB in the last hour\n"
	if code != 0 || out != want {
		t.Errorf("%d %q\nwant %q", code, out, want)
	}
	// the traffic line is the last one, after a stored-mail row too
	f := inSessionWith(tr)
	f.rep.StoredSkipDir = "~/.local/state/mash/acme.demo.bob"
	_, out, _ = runStatus(f, cliframe.Global{Detail: true})
	if !strings.HasSuffix(out, "is not writable\ntraffic:        3.1K messages, 940 KB in the last hour\n") {
		t.Errorf("order: %q", out)
	}
	// the usual text is the line and the mail line, with no traffic
	_, out, _ = runStatus(inSessionWith(tr), cliframe.Global{})
	if out != "acme.demo.bob: ready, online\n"+cmds.MailArrives+"\n" {
		t.Errorf("one line: %q", out)
	}
}

func TestStatusDetailJSONTraffic(t *testing.T) {
	_, js, _ := runStatus(inSessionWith(trafficOf(1554, 1554, 795000, 145000, 3600)), cliframe.Global{JSON: true, Detail: true})
	want := `"session":{"holds_endpoint":true,"hooks":"ran","storage":"ok","channel_writes":0,"last_channel_write":null,"channel_note":null,"traffic":{"last_hour":{"in_msgs":1554,"out_msgs":1554,"in_bytes":795000,"out_bytes":145000},"window_s":3600,"bytes_are_messages_only":true}}`
	if !strings.Contains(js, want) {
		t.Errorf("json %s\nwant it to contain %s", js, want)
	}
}

func TestStatusNoTrafficWithoutASession(t *testing.T) {
	shell := report("acme.demo.bob", false, ok("config", ""), ok("sign-in", ""))
	_, out, _ := runStatus(shell, cliframe.Global{Detail: true})
	if strings.Contains(out, "traffic") {
		t.Errorf("shell: %q", out)
	}
	_, js, _ := runStatus(shell, cliframe.Global{JSON: true, Detail: true})
	if strings.Contains(js, "traffic") {
		t.Errorf("shell json: %s", js)
	}
	// a session with no figures yet says nothing either
	_, out, _ = runStatus(inSessionWith(nil), cliframe.Global{Detail: true})
	_, js, _ = runStatus(inSessionWith(nil), cliframe.Global{JSON: true, Detail: true})
	if strings.Contains(out, "traffic") || strings.Contains(js, "traffic") {
		t.Errorf("no figures: %q %s", out, js)
	}
}
