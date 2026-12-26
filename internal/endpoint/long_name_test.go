package endpoint

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The name in a signed header is the sender's own choice. Whatever it is, the mail is an unknown signer's, the next mail
// arrives, and so it is after a start.
func TestASendersLongNameStopsNothing(t *testing.T) {
	t.Parallel()
	for i, name := range []string{strings.Repeat("n", 64), strings.Repeat("\u4e00", 64), "a..b", ".a", "a.", "\u00e9", `\u002a`, "a'b", "~", "$KV", "*", ">"} {
		t.Run(strconv.Itoa(i)+" "+name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "a", "b")
			cfg := f.cfgState("a", t.TempDir(), true)
			subj := taddr("a").MailSubject()
			id := identity(t, f.creds["b"])
			nc := f.e.ConnAs(t, f.creds["b"], tkey("b"))
			b := f.client(t, "b")
			wait := func(ep *Endpoint, ev *events, text string) {
				t.Helper()
				for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
					if strings.Contains(strings.Join(ev.all(), "\n"), text) {
						return
					}
				}
				t.Errorf("%q did not arrive; connection closed: %v, %v", text, ep.nc.IsClosed(), ep.nc.LastError())
			}
			ep, ev, _, stop, _ := serveLogged(t, cfg, nil)
			for i, text := range []string{"while-it-runs", "while-it-is-stopped"} {
				if i == 1 {
					stop()
				}
				began := time.Now()
				h, err := id.Sign(subj, []byte(text), name, time.Now(), "")
				if err != nil {
					t.Fatal(err)
				}
				publishRaw(t, nc, subj, h.Encode(), text)
				if _, err := b.Send(context.Background(), tdot("a"), "after-"+text, 0); err != nil {
					t.Fatal(err)
				}
				if i == 1 {
					ep, ev, _, _, _ = serveLogged(t, cfg, nil)
				}
				wait(ep, ev, "after-"+text)
				if d := time.Since(began); d > 2500*time.Millisecond {
					t.Errorf("%s: the next mail took %v", text, d)
				}
				if got := strings.Join(ev.all(), "\n"); !strings.Contains(got, "[unknown-signer]") {
					t.Errorf("not shown as an unknown signer's:\n%.300s", got)
				}
			}
			for end := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
				if _, un := malformedConsumerState(t, f, "a"); un == 0 {
					break
				} else if time.Now().After(end) {
					t.Errorf("%d not acknowledged", un)
					break
				}
			}
		})
	}
}
