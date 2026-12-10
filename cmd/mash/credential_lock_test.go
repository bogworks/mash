package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/endpoint"
)

// holdCredentialScanLock takes the credential scan lock of endpoint name the way a running scan does and returns the
// function that releases it.
func (w *world) holdCredentialScanLock(t *testing.T, name string) (release func()) {
	t.Helper()
	env := envFrom(w.env[name])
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
	f, err := os.OpenFile(filepath.Join(dir, "credscan.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }
}

// Two runs that overlap report a permanently refused delivery once in all (the second reads the first's cursor).
func TestCredentialScansOfOneEndpointTakeTurnsAndReportOnce(t *testing.T) {
	w := newWorld(t, "a")
	_, iat0 := credFileOf(t, w, "a")
	w.mailCredential(t, "a", w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5), "2") // wrong version
	release := w.holdCredentialScanLock(t, "a")
	var mu sync.Mutex
	var all []string
	var wg sync.WaitGroup
	done := make(chan struct{}, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reports, _, err := w.scanOnce(t, "a", false)
			if err != nil {
				t.Errorf("scan: %v", err)
			}
			mu.Lock()
			all = append(all, reports...)
			mu.Unlock()
			done <- struct{}{}
		}()
	}
	select {
	case <-done:
		t.Fatal("a run finished while another held the scan lock")
	case <-time.After(500 * time.Millisecond):
	}
	release()
	wg.Wait()
	refused := 0
	for _, r := range all {
		if strings.Contains(r, "mash refused") {
			refused++
		}
	}
	if refused != 1 || len(all) != 1 {
		t.Fatalf("the refused delivery was reported %d times in %q, want once", refused, all)
	}
}

// A run that cannot get the lock stops waiting when its scan budget ends.
func TestCredentialScanStopsWaitingForTheLockWhenItsBudgetEnds(t *testing.T) {
	w := newWorld(t, "a")
	_, iat0 := credFileOf(t, w, "a")
	w.mailCredential(t, "a", w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5), "2")
	release := w.holdCredentialScanLock(t, "a")
	defer release()
	defer endpoint.SetCredentialScanBudgetForTest(300 * time.Millisecond)()
	start := time.Now()
	reports, _, err := w.scanOnce(t, "a", false)
	if !errors.Is(err, endpoint.ErrCredentialScanIncomplete) || len(reports) != 0 {
		t.Fatalf("scan: %v %q", err, reports)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the run waited %s for the lock", d)
	}
}
