package main

import (
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/natsauth"
)

// Every password here is fake.
func TestEndpointCreateNeverPrintsAServerPassword(t *testing.T) {
	h := newFleetEnv(t)
	url := strings.Replace(h.env["MASH_SERVER"], "://", "://bob:FAKEPW@", 1)
	a := ad("pw1")
	so, se, code := h.run("endpoint", "create", a.String(), "--server", url)
	if code != 0 || strings.Contains(so+se, "FAKEPW") || !strings.Contains(so, "MASH_SERVER="+shellQuote(h.env["MASH_SERVER"])+" ") {
		t.Fatalf("%d %q %q", code, so, se)
	}
}

func TestStatusAndDoctorWithCommaInPassword(t *testing.T) {
	for _, url := range []string{
		"tls://bob:FAKE,PW@b.invalid:4222",
		"tls://bob:FAKE,SECRET,PW@b.invalid:4222", // the middle piece has no "@" of its own
	} {
		for _, skip := range []string{"", "1"} {
			h := newFleetEnv(t)
			h.env["MASH_SERVER"] = url
			h.env["MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION"] = skip
			for _, args := range [][]string{{"status"}, {"status", "--json"}, {"doctor"}} {
				so, se, _ := h.run(args...)
				if out := so + se; strings.Contains(out, "FAKE") || strings.Contains(out, "SECRET") || strings.Contains(out, "PW@") {
					t.Errorf("%s skip=%q %v: %s", url, skip, args, out)
				}
			}
		}
	}
}

// A valid list with users: no MASH_SERVER in the Next line, one line that says to set it.
func TestEndpointCreateWithAServerListWithUsers(t *testing.T) {
	h := newFleetEnv(t)
	list := strings.Replace(h.env["MASH_SERVER"], "://", "://a:FAKEPW1@", 1) + "," +
		strings.Replace(h.env["MASH_SERVER"], "://", "://b:FAKEPW2@", 1)
	a := ad("pw2")
	so, se, code := h.run("endpoint", "create", a.String(), "--server", list)
	const say = "Set MASH_SERVER there yourself, without the user and password."
	if code != 0 || strings.Contains(so+se, "FAKE") || strings.Contains(so, "MASH_SERVER=") || !strings.Contains(so, say+"\n") {
		t.Fatalf("%d %q %q", code, so, se)
	}
	if len(say) >= 80 {
		t.Errorf("%d columns", len(say))
	}
}

// A valid list with users that is down: the reason is hidden, and nothing calls the list invalid.
func TestStatusAndDoctorWithAServerListWithUsers(t *testing.T) {
	h := newFleetEnv(t)
	h.env["MASH_SERVER"] = "tls://a:FAKEPW1@b.invalid:4222,tls://c:FAKEPW2@d.invalid:4222"
	for _, args := range [][]string{{"status"}, {"status", "--json"}, {"doctor"}} {
		so, se, code := h.run(args...)
		out := so + se
		text := strings.Join(strings.Fields(out), " ") // the text output folds the sentence
		if code == 0 || strings.Contains(out, "FAKE") || strings.Contains(out, "not valid") || !strings.Contains(text, natsauth.HiddenReason) {
			t.Errorf("%v: %d %s", args, code, out)
		}
		if args[len(args)-1] != "--json" {
			for _, line := range strings.Split(out, "\n") {
				if len(line) >= 80 {
					t.Errorf("%v: %d columns: %s", args, len(line), line)
				}
			}
		}
	}
}
