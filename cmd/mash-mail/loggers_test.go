package main

import (
	"log"
	"os"
	"path/filepath"
	"testing"

	"github.com/bogworks/mash/internal/config"
)

// The loggers the mailbox is opened with write to standard error, each with its prefix.
func TestLoggersWriteToStandardError(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	cfg := config.Config{Owner: "alice", Group: "team", Name: "bot"}
	old := os.Stderr
	os.Stderr = f
	reports, plainReports := loggers(cfg)
	os.Stderr = old
	for _, c := range []struct {
		logger *log.Logger
		want   string
	}{
		{reports, "mash[" + cfg.DisplayName() + "]: a report\n"},
		{plainReports, "mash: a report\n"},
	} {
		if err := f.Truncate(0); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		c.logger.Print("a report")
		got, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != c.want {
			t.Errorf("standard error: %q, want %q", got, c.want)
		}
	}
}
