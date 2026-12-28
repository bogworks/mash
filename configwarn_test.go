//go:build unix

package mash

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/config"
)

// A config.json that every user can write: OptionsFromEnv prints nothing, Open writes the warning to Options.Log, and
// what the commands print once per process is as before.
func TestOpenConfigWarning(t *testing.T) {
	_, dir := emptyEnv(t)
	// No creds file is there, so Open fails before it connects, after it has reported.
	writeConfig(t, dir, map[string]any{"endpoint": alice, "servers": []string{"tls://a:4222"}})
	if err := os.Chmod(filepath.Join(dir, "config.json"), 0o666); err != nil {
		t.Fatal(err)
	}
	var printed bytes.Buffer
	was := config.Warnf
	config.Warnf = config.NewOnceWarner(&printed)
	t.Cleanup(func() { config.Warnf = was })
	stderr := swapStderr(t)
	const says = "writable by every user"

	first, second := fromEnv(t), fromEnv(t)
	var logged lockedBuffer
	for _, o := range []Options{first, second} {
		before := strings.Count(logged.String(), says)
		o.Log = slog.New(slog.NewTextHandler(&logged, nil))
		openFails(t, context.Background(), o, ErrCredentials)
		if n := strings.Count(logged.String(), says) - before; n != 1 {
			t.Errorf("logged %d times: %q", n, logged.String())
		}
	}
	for _, s := range []string{"level=WARN", "endpoint=" + alice} {
		if !strings.Contains(logged.String(), s) {
			t.Errorf("%q does not say %q", logged.String(), s)
		}
	}

	openFails(t, context.Background(), first, ErrCredentials) // no Log
	if printed.Len() != 0 || stderr() != "" {
		t.Errorf("printed %q, standard error %q", printed.String(), stderr())
	}

	if _, err := config.Load(lookup, config.HomeDir(os.Getenv)); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(printed.String(), says); n != 1 {
		t.Errorf("the command's load printed it %d times: %q", n, printed.String())
	}
}
