package endpoint

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/sap"
)

// The takeover of this session's earlier serve is a routine report: it goes to RoutineLog, and without one to Log.
func TestRoutineLog(t *testing.T) {
	var plain, routine bytes.Buffer
	e := &Endpoint{ident: sap.Address{Owner: "acme", Group: "dev", Instance: "alice"}, log: log.New(&plain, "", 0)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	wait := func() {
		e.graceUntil = time.Now().Add(time.Minute)
		e.graceWait(ctx)
	}
	wait()
	if !strings.HasPrefix(plain.String(), "lease: took ") {
		t.Fatalf("with no routine log: %q", plain.String())
	}
	plain.Reset()
	e.routineLog = log.New(&routine, "", 0)
	wait()
	if !strings.HasPrefix(routine.String(), "lease: took ") || plain.Len() != 0 {
		t.Fatalf("routine %q, log %q", routine.String(), plain.String())
	}
}

// A newly taken credential is a routine report; one that was already in the creds file, and a refused one, are not.
func TestServeCredentialReportsByLevel(t *testing.T) {
	f := newFixture(t, "a")
	ctx, cancel := context.WithCancel(context.Background())
	ep, err := Open(ctx, f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	plain, routine := &lockedBuf{}, &lockedBuf{}
	ep.log, ep.routineLog = log.New(plain, "", 0), log.New(routine, "", 0)
	c := &credEnv{ep: ep, ev: &events{}}
	ep.ReportCredentials(c.note)
	done := make(chan struct{})
	go func() { _ = ep.Run(ctx, c.ev.deliver); close(done) }()
	t.Cleanup(func() { cancel(); <-done; ep.Close() })

	tok := f.e.Reissue(t, f.creds["a"], tdot("a"), credIat(t, f.creds["a"])+5)
	for i, body := range []string{tok, tok, "junk"} {
		f.mailCredential(t, "a", body)
		c.waitReports(t, i+1)
	}
	if got := routine.String(); strings.Count(got, "\n") != 1 || !strings.HasPrefix(got, tookLine) {
		t.Errorf("routine log: %q", got)
	}
	for _, want := range []string{"already in the creds file", "mash refused a credential delivery: "} {
		if !strings.Contains(plain.String(), want) {
			t.Errorf("the log does not say %q: %q", want, plain.String())
		}
	}
	if strings.Contains(plain.String(), tookLine) {
		t.Errorf("the log: %q", plain.String())
	}
}
