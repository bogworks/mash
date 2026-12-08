package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The administrator's host holds the creds files `mashctl endpoint create` installed, several of them. The live run
// found that config.Load then refused with "more than one endpoint is installed here"; the script acts as no endpoint.
func TestLoadConfigWithSeveralInstalledEndpoints(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"servers":["tls://127.0.0.1:4222"],"owner":"alice"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"alice.home.laptop", "alice.home.desk", "alice.work.phone"} {
		if err := os.WriteFile(filepath.Join(dir, a+".creds"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"MASH_CONFIG_DIR": dir}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	cfg, err := loadConfig(lookup, t.TempDir())
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.Owner != "alice" || cfg.Name != "" || cfg.URL != "tls://127.0.0.1:4222" {
		t.Fatalf("owner %q name %q url %q", cfg.Owner, cfg.Name, cfg.URL)
	}
}
