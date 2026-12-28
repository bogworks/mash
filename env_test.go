package mash

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/testenv"
)

// emptyEnv gives the test a home of its own with no MASH_* variable, and returns it and the config directory.
func emptyEnv(t *testing.T) (home, dir string) {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "MASH_") || strings.HasPrefix(k, "XDG_") {
			t.Setenv(k, "")
		}
	}
	home = t.TempDir()
	t.Setenv("HOME", home)
	dir = filepath.Join(home, ".config", "mash")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return home, dir
}

func writeFile(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeConfig(t *testing.T, dir string, v map[string]any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "config.json"), raw)
}

func fromEnv(t *testing.T) Options {
	t.Helper()
	o, err := OptionsFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestOptionsFromEnv(t *testing.T) {
	_, dir := emptyEnv(t)
	writeConfig(t, dir, map[string]any{"endpoint": alice, "servers": []string{"tls://a:4222", "tls://b:4222"},
		"ca": "ca.pem", "tls_cert": "/c.pem", "tls_key": "/k.pem", "accept_unverified": true,
		"open_timeout": "3s", "call_timeout": "4s"})
	want := Options{Address: alice, Servers: []string{"tls://a:4222", "tls://b:4222"},
		Credentials: filepath.Join(dir, alice+".creds"), CA: filepath.Join(dir, "ca.pem"), Cert: "/c.pem", Key: "/k.pem",
		openTimeout: 3 * time.Second, callTimeout: 4 * time.Second}
	if got := fromEnv(t); !reflect.DeepEqual(got, want) {
		t.Errorf("config.json:\n got %+v\nwant %+v", got, want)
	}

	for k, v := range map[string]string{"MASH_ENDPOINT": bob, "MASH_SERVER": "nats://c:4222, nats://d:4222",
		"MASH_CREDS": "/bob.creds", "MASH_CA": "/ca2.pem", "MASH_TLS_CERT": "/c2.pem", "MASH_TLS_KEY": "/k2.pem",
		"MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION": "1", "MASH_LAUNCH_TOKEN": "not a token!",
		"MASH_OPEN_TIMEOUT": "5s", "MASH_CALL_TIMEOUT": "6s"} {
		t.Setenv(k, v)
	}
	want = Options{Address: bob, Servers: []string{"nats://c:4222", "nats://d:4222"}, Credentials: "/bob.creds",
		CA: "/ca2.pem", Cert: "/c2.pem", Key: "/k2.pem", DangerouslySkipEncryption: true,
		openTimeout: 5 * time.Second, callTimeout: 6 * time.Second}
	if got := fromEnv(t); !reflect.DeepEqual(got, want) {
		t.Errorf("variables:\n got %+v\nwant %+v", got, want)
	}
}

func TestOptionsFromEnvInstalled(t *testing.T) {
	_, dir := emptyEnv(t)
	fails := func(says ...string) {
		t.Helper()
		_, err := OptionsFromEnv()
		wantKind(t, err, nil)
		for _, s := range says {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("%q does not say %q", err, s)
			}
		}
	}
	fails("set MASH_ENDPOINT")
	t.Setenv("MASH_SERVER", "tls://a:4222")
	writeFile(t, filepath.Join(dir, alice+".creds"), nil)
	if o := fromEnv(t); o.Address != alice || o.Credentials != filepath.Join(dir, alice+".creds") {
		t.Errorf("one installed: %+v", o)
	}
	writeFile(t, filepath.Join(dir, bob+".creds"), nil)
	fails("MASH_ENDPOINT", alice, bob)
	t.Setenv("MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION", "yes")
	fails("MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION")
}

// Open and the endpoint it makes use the configuration's time limits, and the defaults without them.
func TestOpenTimeouts(t *testing.T) {
	d := start(t, testenv.Options{})
	o, _ := d.add(t, alice)
	if e := openOK(t, o); e.callTimeout != config.DefaultCallTimeout {
		t.Errorf("call timeout %v", e.callTimeout)
	}
	o.callTimeout = 7 * time.Second
	if e := openOK(t, o); e.callTimeout != 7*time.Second {
		t.Errorf("call timeout %v", e.callTimeout)
	}
	silent := listen(t, func(net.Conn) {})
	o.Servers, o.openTimeout = []string{"nats://" + silent}, time.Second
	began := time.Now()
	openFails(t, context.Background(), o, ErrUnreachable)
	if took := time.Since(began); took > 8*time.Second {
		t.Errorf("open_timeout of 1s: Open took %v", took)
	}
}

// files is every file and directory under roots, with its mode and content.
func files(t *testing.T, roots ...string) (out []string) {
	t.Helper()
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			var body []byte
			if !entry.IsDir() {
				body, err = os.ReadFile(p)
			}
			// A hash: a failure must not print what a credentials file holds.
			out = append(out, fmt.Sprintf("%s %v %x", p, info.Mode(), sha256.Sum256(body)))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// The options from the environment carry the name rule, and opening writes no file.
func TestOpenFromEnv(t *testing.T) {
	d := start(t, testenv.Options{})
	o, _ := d.add(t, alice)
	home, dir := emptyEnv(t)
	state, cwd := t.TempDir(), t.TempDir()
	t.Setenv("MASH_STATE_DIR", state)
	t.Chdir(cwd)
	raw, err := os.ReadFile(o.Credentials)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, alice+".creds"), raw)
	t.Setenv("MASH_SERVER", d.env.URL)
	t.Setenv("MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION", "1")

	before := files(t, home, state, cwd)
	if err := openOK(t, fromEnv(t)).Close(); err != nil {
		t.Fatal(err)
	}
	if after := files(t, home, state, cwd); !reflect.DeepEqual(before, after) {
		t.Errorf("files before:\n%v\nafter:\n%v", before, after)
	}

	rule := filepath.Join(dir, "rule.json")
	writeFile(t, rule, []byte(`{"version":1,"rules":[{"id":"no-design","match":{"instance":{"is":"design"}},`+
		`"message":"design is not allowed here"}]}`))
	writeConfig(t, dir, map[string]any{"name_rule_file": rule})
	err = openFails(t, context.Background(), fromEnv(t), nil)
	if !strings.Contains(err.Error(), "design is not allowed here") {
		t.Errorf("%q is not the rule's refusal", err)
	}
}
