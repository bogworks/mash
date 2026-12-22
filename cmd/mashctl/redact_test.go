package main

import (
	"strings"
	"testing"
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
	const url = "tls://bob:FAKE,PW@b.invalid:4222"
	for _, skip := range []string{"", "1"} {
		h := newFleetEnv(t)
		h.env["MASH_SERVER"] = url
		h.env["MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION"] = skip
		for _, args := range [][]string{{"status"}, {"status", "--json"}, {"doctor"}} {
			so, se, _ := h.run(args...)
			if out := so + se; strings.Contains(out, "FAKE") || strings.Contains(out, "PW@") {
				t.Errorf("skip=%q %v: %s", skip, args, out)
			}
		}
	}
}
