package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/store"
	"github.com/nats-io/nats.go/jetstream"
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

// jsonDiagnostic is what a --json answer says is wrong, and the server labels it holds.
func jsonDiagnostic(t *testing.T, out string) (why string, servers []string) {
	t.Helper()
	type row struct{ Server, Reason string }
	var v struct {
		row
		Error   string
		Servers []row
		Checks  []struct{ Name, State, Detail string }
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("not JSON: %v: %s", err, out)
	}
	why = v.Error
	for _, r := range append(v.Servers, v.row) {
		if r.Server != "" {
			why, servers = why+r.Reason, append(servers, r.Server)
		}
	}
	for _, c := range v.Checks {
		if c.Name == "server" && c.State == "fail" {
			why = c.Detail
		}
	}
	return why, servers
}

// jsonSentenceAndHint is two fields of a --json answer: "error" and "hint" of status, or "detail" and "fix" of
// doctor's failed server check.
func jsonSentenceAndHint(t *testing.T, verb, out string) (sentence, hint string) {
	t.Helper()
	var v struct {
		Error, Hint string
		Checks      []struct{ Name, State, Detail, Fix string }
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("not JSON: %v: %s", err, out)
	}
	if verb != "doctor" {
		return v.Error, v.Hint
	}
	for _, c := range v.Checks {
		if c.Name == "server" && c.State == "fail" {
			return c.Detail, c.Fix
		}
	}
	return "", ""
}

func TestStatusAndDoctorWithCommaInPassword(t *testing.T) {
	rawStderr = true // the lines as printed, for the width
	defer func() { rawStderr = false }()
	for _, url := range []string{
		"tls://bob:FAKE,PW@b.invalid:4222",
		"tls://bob:FAKE,SECRET,PW@b.invalid:4222", // the middle piece has no "@" of its own
	} {
		for _, skip := range []string{"", "1"} {
			h := newFleetEnv(t)
			h.env["MASH_SERVER"] = url
			h.env["MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION"] = skip
			// the last piece has no scheme, so without the override the list is refused as plain
			want := []string{"refusing a plain connection", "percent-encode a password", "tls:// (wss:// for WebSocket)"}
			if skip != "" {
				// the list is refused before any server is tried, and no entry is named
				want = []string{"an address in the server list is not a server address", "percent-encode the password"}
			}
			for _, args := range [][]string{{"status"}, {"status", "--json"}, {"doctor"}, {"doctor", "--json"}} {
				so, se, code := h.run(args...)
				out := so + se
				if strings.Contains(out, "FAKE") || strings.Contains(out, "SECRET") || strings.Contains(out, "PW@") {
					t.Errorf("%s skip=%q %v: %s", url, skip, args, out)
				}
				why := strings.Join(strings.Fields(out), " ") // the text output folds the sentence
				if args[len(args)-1] == "--json" {
					_, servers := jsonDiagnostic(t, so)
					sentence, hint := jsonSentenceAndHint(t, args[0], so)
					wantSentence := "refusing a plain connection to an address in the server list"
					wantHint := "use tls:// (wss:// for WebSocket) for all; percent-encode a password"
					if skip != "" {
						wantSentence = "an address in the server list is not a server address"
						wantHint = "take the user and password out, or percent-encode the password; each address is tls://host:4222"
					}
					if sentence != wantSentence || hint != wantHint {
						t.Errorf("%s %v: %q, hint %q", url, args, sentence, hint)
					}
					why = sentence + "; " + hint
					for i, s := range servers {
						if label := fmt.Sprintf("server %d of %d", i+1, len(servers)); s != label {
							t.Errorf("%s %v: server %q, want %q", url, args, s, label)
						}
					}
					if args[0] == "status" && skip != "" && len(servers) != 0 {
						t.Errorf("%s %v: %d servers, want none", url, args, len(servers))
					}
				} else {
					for _, line := range strings.Split(out, "\n") {
						if len(line) > 80 {
							t.Errorf("%v: %d columns: %s", args, len(line), line)
						}
					}
				}
				for _, w := range want {
					if code != 1 || !strings.Contains(why, w) {
						t.Errorf("%s skip=%q %v: exit %d, no %q: %s", url, skip, args, code, w, out)
					}
				}
			}
		}
	}
}

// Two servers that cannot be named, one up and one down: each has its own label, and doctor names the one it probed.
func TestStatusAndDoctorLabelServersThatCannotBeNamed(t *testing.T) {
	h := newFleetEnv(t)
	h.env["MASH_SERVER"] = strings.Replace(h.env["MASH_SERVER"], "://", "://a:FAKEPW1@", 1) +
		",nats://c:FAKEPW2@d.invalid:4222"
	so, se, code := h.run("status")
	if code != 1 || strings.Contains(so+se, "FAKE") ||
		!strings.Contains(so, "server 1 of 2: ok, ") || !strings.Contains(so, "server 2 of 2: not ok: ") {
		t.Errorf("status: %d %q %q", code, so, se)
	}
	so, se, code = h.run("status", "--json")
	_, servers := jsonDiagnostic(t, so)
	if code != 1 || strings.Contains(so+se, "FAKE") || !slices.Equal(servers, []string{"server 1 of 2", "server 2 of 2"}) {
		t.Errorf("status --json: %d %q %q", code, so, se)
	}
	so, se, _ = h.run("doctor")
	if strings.Contains(so+se, "FAKE") || !strings.Contains(so, "server 1 of 2\n") || strings.Contains(so, "d.invalid") {
		t.Errorf("doctor: %q %q", so, se)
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

// A valid list with users: mash's own reasons and a local file's are kept, the NATS client's are hidden.
func TestStatusAndDoctorWithAServerListWithUsers(t *testing.T) {
	const down = "tls://a:FAKEPW1@b.invalid:4222,tls://c:FAKEPW2@d.invalid:4222"
	for _, c := range []struct {
		name, list, key, value, want string
		doctor                       bool // doctor reaches the same reason
	}{
		{"down", down, "", "", serverSilent, true},
		{"no creds file", down, "MASH_ADMIN_CREDS", "/nonexistent/admin.creds", "/nonexistent/admin.creds", false},
		{"client's reason", "", "", "", natsauth.HiddenReason, true},
	} {
		h := newFleetEnv(t)
		if c.list == "" { // tls to a server without it: the reason is the client's
			u := strings.Replace(h.env["MASH_SERVER"], "nats://", "tls://a:FAKEPW1@", 1)
			c.list = u + "," + strings.Replace(u, "a:FAKEPW1@", "c:FAKEPW2@", 1)
		}
		h.env["MASH_SERVER"] = c.list
		if c.key != "" {
			h.env[c.key] = c.value
		}
		cmds := [][]string{{"status"}, {"status", "--json"}}
		if c.doctor {
			cmds = append(cmds, []string{"doctor"}, []string{"doctor", "--json"})
		}
		for _, args := range cmds {
			so, se, code := h.run(args...)
			out := so + se
			text := strings.Join(strings.Fields(out), " ") // the text output folds the sentence
			if args[len(args)-1] == "--json" {
				text, _ = jsonDiagnostic(t, so)
			}
			if code == 0 || strings.Contains(out, "FAKE") || strings.Contains(out, "not valid") || !strings.Contains(text, c.want) {
				t.Errorf("%s %v: %d, no %q: %s", c.name, args, code, c.want, out)
			}
			if args[len(args)-1] != "--json" {
				for _, line := range strings.Split(out, "\n") {
					if c.key == "" && len(line) >= 80 { // a path is not folded
						t.Errorf("%s %v: %d columns: %s", c.name, args, len(line), line)
					}
				}
			}
		}
	}
}

// A CA file that cannot be read is a local fault: it is named although the address holds a password.
func TestStatusAndDoctorKeepALocalFileError(t *testing.T) {
	h := newFleetEnv(t)
	u := strings.Replace(h.env["MASH_SERVER"], "nats://", "tls://a:FAKEPW1@", 1)
	h.env["MASH_SERVER"] = u + "," + strings.Replace(u, "a:FAKEPW1@", "c:FAKEPW2@", 1)
	h.env["MASH_CA"] = "/nonexistent/ca.pem"
	for _, args := range [][]string{{"status", "--json"}, {"doctor", "--json"}} {
		so, se, code := h.run(args...)
		why, _ := jsonDiagnostic(t, so)
		if code == 0 || strings.Contains(so+se, "FAKE") || !strings.Contains(why, "/nonexistent/ca.pem") {
			t.Errorf("%v: %d %s%s", args, code, so, se)
		}
	}
}

// A storage error after the sign-in is mash's own: it is named although the addresses hold passwords.
func TestStatusNamesAStorageErrorWithAServerListWithUsers(t *testing.T) {
	h := newFleetEnv(t)
	provisionAs(t, h.e, "x", admin.Meta{})
	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	if err := js.DeleteKeyValue(context.Background(), store.LeaseBucket); err != nil {
		t.Fatal(err)
	}
	// a plain stream under the bucket's name: reading it as a bucket fails, after the sign-in
	if _, err := js.CreateStream(context.Background(), jetstream.StreamConfig{Name: "KV_" + store.LeaseBucket, Subjects: []string{"x.>"}}); err != nil {
		t.Fatal(err)
	}
	u := h.env["MASH_SERVER"]
	h.env["MASH_SERVER"] = strings.Replace(u, "nats://", "nats://a:FAKEPW1@", 1) + "," + strings.Replace(u, "nats://", "nats://c:FAKEPW2@", 1)
	out, errb, code := h.run("status")
	if all := out + errb; code != 1 || !strings.Contains(all, "not ok: ") || strings.Contains(all, "FAKE") ||
		strings.Contains(strings.Join(strings.Fields(all), " "), natsauth.HiddenReason) || !strings.Contains(all, "lease bucket") {
		t.Fatalf("%d %s", code, all)
	}
}
