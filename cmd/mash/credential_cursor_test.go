package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/credswap"
	"github.com/bogworks/mash/internal/endpoint"
)

// The credential scan keeps a cursor (ADR 0225): a flood of ordinary mail before a delivery is scanned once.

func (w *world) floodOrdinary(t *testing.T, to string, n int) {
	t.Helper()
	nc := w.e.Conn(t, w.e.AdminCreds)
	for range n {
		m := nats.NewMsg(tAddr(to).MailSubject())
		m.Data = []byte("ordinary")
		m.Header.Set("Mash-Kind", "fyi")
		if _, err := nc.RequestMsg(m, 15*time.Second); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
}

// scanOnce opens a fresh client of endpoint name (state directory kept unless noState), runs one TakeCredentials, and
// returns what it reported, its error and the cursor file's line ("" when there is none).
func (w *world) scanOnce(t *testing.T, name string, noState bool) (reports []string, cursor string, err error) {
	t.Helper()
	env := envFrom(w.env[name])
	cfg, lerr := config.Load(config.LookupFromFunc(env), env("HOME"))
	if lerr != nil {
		t.Fatal(lerr)
	}
	dir, derr := endpoint.SpoolDir(cfg)
	if derr != nil {
		t.Fatal(derr)
	}
	if noState {
		cfg.StateDir = ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ep, oerr := endpoint.OpenClientWith(ctx, cfg, endpoint.ClientOptions{Inbox: true})
	if oerr != nil {
		t.Fatal(oerr)
	}
	defer ep.Close()
	reports, err = ep.TakeCredentials(ctx)
	b, _ := os.ReadFile(filepath.Join(dir, "credscan"))
	return reports, strings.TrimSpace(string(b)), err
}

func cursorSeq(t *testing.T, line string) uint64 {
	t.Helper()
	i := strings.LastIndex(line, " ")
	if i < 0 {
		t.Fatalf("cursor %q", line)
	}
	n, err := strconv.ParseUint(line[i+1:], 10, 64)
	if err != nil {
		t.Fatalf("cursor %q: %v", line, err)
	}
	return n
}

func TestCredentialCursorLetsARunReachADeliveryBeneathAFlood(t *testing.T) {
	w := newWorld(t, "a")
	_, iat0 := credFileOf(t, w, "a")
	w.floodOrdinary(t, "a", 400) // more than three batches
	w.mailCredential(t, "a", w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5), "1")
	defer endpoint.SetCredentialScanMaxBatchesForTest(1)()
	var prev uint64
	incomplete := 0
	for run := 1; run <= 8; run++ {
		reports, cur, err := w.scanOnce(t, "a", false)
		if err == nil {
			if len(reports) != 1 || !strings.Contains(reports[0], "mash took a new credential") {
				t.Fatalf("run %d: %q", run, reports)
			}
			if incomplete < 2 {
				t.Fatalf("the delivery was taken after %d incomplete runs, want a flood to need more", incomplete)
			}
			if _, iat := credFileOf(t, w, "a"); iat != iat0+5 {
				t.Fatalf("iat %d, want %d", iat, iat0+5)
			}
			return
		}
		if !errors.Is(err, endpoint.ErrCredentialScanIncomplete) || len(reports) != 0 {
			t.Fatalf("run %d: %v %q", run, err, reports)
		}
		incomplete++
		n := cursorSeq(t, cur)
		if n <= prev {
			t.Fatalf("run %d: cursor %d did not advance past %d", run, n, prev)
		}
		prev = n
	}
	t.Fatal("the delivery was never taken")
}

func TestCredentialCursorOfAnotherStreamOrDamagedIsIgnored(t *testing.T) {
	w := newWorld(t, "a")
	_, iat0 := credFileOf(t, w, "a")
	w.floodOrdinary(t, "a", 300)
	w.mailCredential(t, "a", w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5), "1")
	env := envFrom(w.env["a"])
	cfg, err := config.Load(config.LookupFromFunc(env), env("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	dir, err := endpoint.SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A cursor beyond the delivery, from a stream that was recreated since, must not skip it.
	if err := os.WriteFile(filepath.Join(dir, "credscan"), []byte("JS_OLD@2020-01-01T00:00:00Z 100000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reports, cur, err := w.scanOnce(t, "a", false)
	if err != nil || len(reports) != 1 {
		t.Fatalf("scan: %v %q", err, reports)
	}
	if strings.HasPrefix(cur, "JS_OLD@") || cursorSeq(t, cur) >= 100000 {
		t.Fatalf("the cursor is still the other stream's: %q", cur)
	}
	// A damaged cursor starts at the first sequence: one batch cannot finish the scan.
	defer endpoint.SetCredentialScanMaxBatchesForTest(1)()
	for _, bad := range []string{"garbage", "id notanumber", ""} {
		if err := os.WriteFile(filepath.Join(dir, "credscan"), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := w.scanOnce(t, "a", false); !errors.Is(err, endpoint.ErrCredentialScanIncomplete) {
			t.Fatalf("damaged %q: %v, want a scan from the first sequence", bad, err)
		}
	}
}

func TestCredentialCursorBeyondTheStreamEndIsIgnored(t *testing.T) {
	w := newWorld(t, "a")
	_, iat0 := credFileOf(t, w, "a")
	w.floodOrdinary(t, "a", 20)
	// A first scan of ordinary mail leaves a cursor that carries this stream's real identity.
	if reports, _, err := w.scanOnce(t, "a", false); err != nil || len(reports) != 0 {
		t.Fatalf("first scan: %v %q", err, reports)
	}
	env := envFrom(w.env["a"])
	cfg, err := config.Load(config.LookupFromFunc(env), env("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	dir, err := endpoint.SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "credscan"))
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(b))
	id := line[:strings.LastIndex(line, " ")]
	w.mailCredential(t, "a", w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5), "1")
	// The same stream, but a sequence far above its last: the cursor is damaged and must not skip the delivery.
	if err := os.WriteFile(filepath.Join(dir, "credscan"), []byte(id+" 100000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reports, cur, err := w.scanOnce(t, "a", false)
	if err != nil || len(reports) != 1 || !strings.Contains(reports[0], "mash took a new credential") {
		t.Fatalf("scan: %v %q", err, reports)
	}
	if cursorSeq(t, cur) >= 100000 {
		t.Fatalf("the cursor is still beyond the stream: %q", cur)
	}
}

func TestCredentialCursorPassesARefusedDeliveryAfterReportingItOnce(t *testing.T) {
	w := newWorld(t, "a")
	_, iat0 := credFileOf(t, w, "a")
	w.floodOrdinary(t, "a", 200)
	w.mailCredential(t, "a", w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5), "2") // wrong version
	w.floodOrdinary(t, "a", 5)
	reports, cur, err := w.scanOnce(t, "a", false)
	if err != nil || len(reports) != 1 || !strings.Contains(reports[0], "mash refused") {
		t.Fatalf("run 1: %v %q", err, reports)
	}
	if n := cursorSeq(t, cur); n < 206 {
		t.Fatalf("the cursor %d did not pass the refused delivery and the mail behind it", n)
	}
	// The next run starts after the refused delivery: it reports nothing.
	defer endpoint.SetCredentialScanMaxBatchesForTest(1)()
	reports2, cur2, err := w.scanOnce(t, "a", false)
	if err != nil || len(reports2) != 0 {
		t.Fatalf("run 2: %v %q", err, reports2)
	}
	if cur2 != cur {
		t.Fatalf("the cursor moved from %q to %q with nothing new", cur, cur2)
	}
}

func TestCredentialCursorStopsBeforeADeliveryWhoseSwapFoundTheCredsFileChanged(t *testing.T) {
	w := newWorld(t, "a")
	raw0, iat0 := credFileOf(t, w, "a")
	w.floodOrdinary(t, "a", 200)
	w.mailCredential(t, "a", w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5), "1")
	w.floodOrdinary(t, "a", 5)
	// The first swap sees the creds file change after it was judged: it writes nothing and reports nothing.
	creds := w.env["a"]["MASH_CREDS"]
	fired := false
	defer credswap.SetAfterCheckForTest(func() {
		if fired {
			return
		}
		fired = true
		if err := os.WriteFile(creds, append(append([]byte{}, raw0...), '\n'), 0o600); err != nil {
			t.Error(err)
		}
	})()
	reports, cur, err := w.scanOnce(t, "a", false)
	if err != nil || len(reports) != 0 || !fired {
		t.Fatalf("run 1: %v %q (swap reached: %v)", err, reports, fired)
	}
	if n := cursorSeq(t, cur); n < 200 || n > 201 {
		t.Fatalf("the cursor %d should pass the ordinary mail and stop before the delivery (sequence ~201)", n)
	}
	if _, iat := credFileOf(t, w, "a"); iat != iat0 {
		t.Fatalf("iat %d, the first swap must write nothing", iat)
	}
	// The cause is gone: the next run starts at the delivery and takes it.
	defer endpoint.SetCredentialScanMaxBatchesForTest(1)()
	reports2, _, err := w.scanOnce(t, "a", false)
	if err != nil || len(reports2) != 1 || !strings.Contains(reports2[0], "mash took a new credential") {
		t.Fatalf("run 2: %v %q", err, reports2)
	}
	if _, iat := credFileOf(t, w, "a"); iat != iat0+5 {
		t.Fatalf("iat %d, want %d", iat, iat0+5)
	}
}

func TestCredentialCursorStopsBeforeADeliveryWhoseSwapFailedTransiently(t *testing.T) {
	w := newWorld(t, "a")
	_, iat0 := credFileOf(t, w, "a")
	w.floodOrdinary(t, "a", 200)
	w.mailCredential(t, "a", w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5), "1")
	w.floodOrdinary(t, "a", 5)
	// Another writer holds the creds file's lock: the swap times out, which says nothing about the delivery.
	lock, err := os.OpenFile(w.env["a"]["MASH_CREDS"]+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	restore := credswap.SetLockWaitForTest(100 * time.Millisecond)
	reports, cur, err := w.scanOnce(t, "a", false)
	restore()
	if err != nil || len(reports) != 1 || !strings.Contains(reports[0], "locked by another writer") {
		t.Fatalf("run 1: %v %q", err, reports)
	}
	if n := cursorSeq(t, cur); n < 200 || n > 201 {
		t.Fatalf("the cursor %d should pass the ordinary mail and stop before the delivery (sequence ~201)", n)
	}
	if _, iat := credFileOf(t, w, "a"); iat != iat0 {
		t.Fatalf("iat %d, the failed swap must write nothing", iat)
	}
	// The lock is released: the next run starts at the delivery and takes it.
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	reports2, _, err := w.scanOnce(t, "a", false)
	if err != nil || len(reports2) != 1 || !strings.Contains(reports2[0], "mash took a new credential") {
		t.Fatalf("run 2: %v %q", err, reports2)
	}
	if _, iat := credFileOf(t, w, "a"); iat != iat0+5 {
		t.Fatalf("iat %d, want %d", iat, iat0+5)
	}
}

func TestCredentialCursorLetsARunReachAValidDeliveryBehindARefusedOneAndAFlood(t *testing.T) {
	w := newWorld(t, "a")
	_, iat0 := credFileOf(t, w, "a")
	w.mailCredential(t, "a", w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+4), "2") // wrong version
	w.floodOrdinary(t, "a", 400)                                                                         // more than three batches
	w.mailCredential(t, "a", w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5), "1")
	defer endpoint.SetCredentialScanMaxBatchesForTest(1)()
	refused := 0
	for run := 1; run <= 10; run++ {
		reports, _, err := w.scanOnce(t, "a", false)
		for _, r := range reports {
			if strings.Contains(r, "mash refused") {
				refused++
			}
		}
		if err == nil {
			if len(reports) == 0 || !strings.Contains(reports[len(reports)-1], "mash took a new credential") {
				t.Fatalf("run %d: %q", run, reports)
			}
			if refused != 1 {
				t.Fatalf("the refused delivery was reported %d times, want once", refused)
			}
			if _, iat := credFileOf(t, w, "a"); iat != iat0+5 {
				t.Fatalf("iat %d, want %d", iat, iat0+5)
			}
			return
		}
		if !errors.Is(err, endpoint.ErrCredentialScanIncomplete) {
			t.Fatalf("run %d: %v %q", run, err, reports)
		}
	}
	t.Fatal("the valid delivery behind a refused one was never taken")
}

func TestCredentialScanWritesNoCursorWithoutAStateDir(t *testing.T) {
	w := newWorld(t, "a")
	w.floodOrdinary(t, "a", 300)
	defer endpoint.SetCredentialScanMaxBatchesForTest(1)()
	_, cur, err := w.scanOnce(t, "a", true)
	if !errors.Is(err, endpoint.ErrCredentialScanIncomplete) || cur != "" {
		t.Fatalf("scan: %v, cursor %q", err, cur)
	}
}

func TestCredentialScanBudgetEndsTheWaitForAHeldCredsLock(t *testing.T) {
	w := newWorld(t, "a")
	_, iat0 := credFileOf(t, w, "a")
	w.mailCredential(t, "a", w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5), "1")
	lock, err := os.OpenFile(w.env["a"]["MASH_CREDS"]+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer credswap.SetLockWaitForTest(time.Minute)()
	defer endpoint.SetCredentialScanBudgetForTest(300 * time.Millisecond)()
	start := time.Now()
	reports, _, err := w.scanOnce(t, "a", false)
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("the scan took %v, its budget was 300ms", el)
	}
	if err != nil && !errors.Is(err, endpoint.ErrCredentialScanIncomplete) {
		t.Fatalf("scan: %v", err)
	}
	if err == nil && (len(reports) != 1 || !strings.Contains(reports[0], "locked by another writer")) {
		t.Fatalf("reports %q", reports)
	}
	if _, iat := credFileOf(t, w, "a"); iat != iat0 {
		t.Fatalf("iat %d, the failed swap must write nothing", iat)
	}
}
