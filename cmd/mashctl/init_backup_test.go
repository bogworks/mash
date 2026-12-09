package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A config.json that cannot be read is saved as config.json.bak.<time> and replaced by a new one (decision 330); one
// that holds the same settings is left alone and makes no backup.
func TestInitBacksUpAConfigJSONItCannotRead(t *testing.T) {
	for name, edit := range map[string]func(t *testing.T, a *initer, cfgPath string) string{
		"not json":   func(t *testing.T, a *initer, p string) string { return writeOld(t, p, "{ this is not json") },
		"wrong type": func(t *testing.T, a *initer, p string) string { return writeOld(t, p, "{\"owner\": 7}\n") },
		"bad signing pub": func(t *testing.T, a *initer, p string) string {
			return editAfterInit(t, a, p, "not an account key")
		},
		"signing pub type": func(t *testing.T, a *initer, p string) string { return editAfterInit(t, a, p, 12) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newApplyEnv(t)
			a := newIniter(t, e)
			cfgPath := filepath.Join(a.env["MASH_CONFIG_DIR"], "config.json")
			old := edit(t, a, cfgPath)
			out, errb, code := a.init()
			baks := bakFiles(t, cfgPath)
			if code != 0 || len(baks) != 1 || !strings.Contains(errb, "backed up "+cfgPath+" to "+baks[0]+"\n") {
				t.Fatalf("%d\n%s\n%s\n%v", code, out, errb, baks)
			}
			if b, _ := os.ReadFile(baks[0]); string(b) != old {
				t.Errorf("the backup holds %q", b)
			}
			if fi, err := os.Stat(baks[0]); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("backup mode %v %v", fi, err)
			}
			var got struct {
				Owner string `json:"owner"`
			}
			if err := json.Unmarshal(mustRead(t, cfgPath), &got); err != nil || got.Owner != "alice" {
				t.Errorf("the new config.json: %q %v", mustRead(t, cfgPath), err)
			}
			// a rerun finds the new file as it should be: no second backup
			out, errb, code = a.init()
			if code != 0 || !strings.Contains(out, "Already initialized") || strings.Contains(errb, "backed up") || len(bakFiles(t, cfgPath)) != 1 {
				t.Errorf("rerun: %d\n%s\n%s", code, out, errb)
			}
		})
	}
}

// A dry run says what it would do and makes no backup.
func TestInitDryRunMakesNoBackup(t *testing.T) {
	e := newApplyEnv(t)
	a := newIniter(t, e)
	cfgPath := filepath.Join(a.env["MASH_CONFIG_DIR"], "config.json")
	writeOld(t, cfgPath, "{ not json")
	before := tree(t, a.root)
	if out, errb, code := a.init("--dry-run"); code != 0 || !strings.Contains(out, "Would initialize") || strings.Contains(errb, "backed up") {
		t.Fatalf("%d\n%s\n%s", code, out, errb)
	}
	sameTree(t, before, tree(t, a.root))
}

// writeOld puts text where config.json goes (0644, as an editor leaves it) and returns it.
func writeOld(t *testing.T, path, text string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return text
}

// editAfterInit runs init once, then sets signing_key_pub in the config.json it wrote to v, and returns the new text.
func editAfterInit(t *testing.T, a *initer, path string, v any) string {
	t.Helper()
	if _, errb, code := a.init(); code != 0 {
		t.Fatalf("first init: %d %s", code, errb)
	}
	var m map[string]any
	if err := json.Unmarshal(mustRead(t, path), &m); err != nil {
		t.Fatal(err)
	}
	m["signing_key_pub"] = v
	b, _ := json.MarshalIndent(m, "", "  ")
	return writeOld(t, path, string(b)+"\n")
}
