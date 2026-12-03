//go:build unix

package ctlkeys

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A FIFO with no writer must be refused, not block the open forever.
func TestReadOwnedFileRefusesFIFOWithoutBlocking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ReadOwnedFile(path, "system_creds")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("err = %v, want one containing %q", err, "not a regular file")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadOwnedFile blocked on a FIFO")
	}
}

// A seed link to a FIFO with no writer is refused as not a regular file, never blocking the open.
func TestReadSeedLinkToFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	link := filepath.Join(dir, "link.nk")
	if err := os.Symlink(fifo, link); err != nil {
		t.Fatal(err)
	}
	captureWarn(t)
	done := make(chan error, 1)
	go func() {
		_, err := readSeed(link, accountKind)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("err = %v, want one containing %q", err, "not a regular file")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("readSeed blocked on a FIFO")
	}
}
