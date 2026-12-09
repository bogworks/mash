//go:build unix

package ctlkeys

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/config"
)

// A different operator.jwt is saved as operator.jwt.bak.<time> and replaced (decision 330); the same token is a
// no-op that makes no backup.
func TestInstallOperatorJWTBacksUpADifferentOne(t *testing.T) {
	var notes []string
	restore := config.Notef
	config.Notef = func(f string, a ...any) { notes = append(notes, fmt.Sprintf(f, a...)) }
	t.Cleanup(func() { config.Notef = restore })
	a, dir := newStore(t)
	path := filepath.Join(dir, OperatorJWTFile)
	if created, err := a.InstallOperatorJWT("first.token"); err != nil || !created {
		t.Fatalf("first: %v %v", created, err)
	}
	if created, err := a.InstallOperatorJWT("first.token"); err != nil || created {
		t.Fatalf("same token: %v %v", created, err)
	}
	if m, _ := filepath.Glob(path + ".bak.*"); len(m) != 0 || len(notes) != 0 {
		t.Fatalf("the same token made a backup: %v %v", m, notes)
	}
	created, err := a.InstallOperatorJWT("second.token")
	if err != nil || !created {
		t.Fatalf("different token: %v %v", created, err)
	}
	baks, _ := filepath.Glob(path + ".bak.*")
	if len(baks) != 1 {
		t.Fatalf("backups %v", baks)
	}
	if b, _ := os.ReadFile(baks[0]); string(b) != "first.token\n" {
		t.Errorf("the backup holds %q", b)
	}
	if mode(t, baks[0]) != 0o600 || mode(t, path) != 0o600 {
		t.Errorf("modes %v %v", mode(t, baks[0]), mode(t, path))
	}
	if got, _ := a.OperatorJWT(); got != "second.token" {
		t.Errorf("the stored token is %q", got)
	}
	if len(notes) != 1 || !strings.HasPrefix(notes[0], "backed up "+path+" to "+path+".bak.") {
		t.Errorf("notes %v", notes)
	}
}
