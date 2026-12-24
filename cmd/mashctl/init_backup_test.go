package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nats-io/nkeys"
)

// A config.json that is not JSON, or has a setting of the wrong type, is saved as config.json.bak.<time> and replaced by
// a new one (decision 330); one that holds the same settings is left alone and makes no backup.
func TestInitBacksUpAConfigJSONItCannotRead(t *testing.T) {
	for name, text := range map[string]string{
		"wrong type":         "{\"owner\": 7}\n",
		"servers type":       "{\"servers\": 7}\n",
		"features type":      "{\"features\": 7}\n",
		"name rule type":     "{\"name_rule_required\": 7}\n",
		"limits type":        "{\"limits\": {\"inbox_max_age\": 7}}\n",
		"a file .absent too": "{\"owner\": 7}\n",
	} {
		t.Run(name, func(t *testing.T) {
			e := newApplyEnv(t)
			a := newIniter(t, e)
			cfgPath := filepath.Join(a.env["MASH_CONFIG_DIR"], "config.json")
			old := writeOld(t, cfgPath, text)
			if name == "a file .absent too" {
				writeOld(t, cfgPath+".absent", "{ never read")
			}
			out, errb, code := a.init()
			baks := bakFiles(t, cfgPath)
			if code != 0 || len(baks) != 1 || !strings.Contains(flat(errb), flat("backed up "+cfgPath+" to "+baks[0])) {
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

// A config.json that is not JSON is replaced when the signing key is named by the setup file or held by the key folder.
func TestInitReplacesNotJSONWithASigningKeyInSight(t *testing.T) {
	e, sk, osk := strictEnv(t)
	skPub, _ := sk.PublicKey()
	a := initStrict(t, e, sk, osk, true)
	cfgPath := filepath.Join(a.env["MASH_CONFIG_DIR"], "config.json")
	signing := a.vals["signing_key"]
	for n, c := range []struct {
		text    string
		signing any // the setup file's signing_key: nil leaves the key folder's as the only one
	}{{"{ this is not json", signing}, {"[]\n", nil}} {
		a.vals["signing_key"] = c.signing
		old := writeOld(t, cfgPath, c.text)
		before := bakFiles(t, cfgPath)
		out, errb, code := a.init()
		baks := bakFiles(t, cfgPath)
		if code != 0 || len(baks) != n+1 || len(before) != n || !strings.Contains(errb, "backed up") {
			t.Fatalf("%d: %d\n%s\n%s\n%v", n, code, out, errb, baks)
		}
		kept := false
		for _, b := range baks {
			kept = kept || string(mustRead(t, b)) == old
		}
		if got, raw := configSigningPub(t, a.env["MASH_CONFIG_DIR"]); !kept || got != skPub {
			t.Errorf("%d: backup kept %v, signing_key_pub %q\n%s", n, kept, got, raw)
		}
	}
}

// init refuses, and changes nothing, for a config.json that is not JSON when no signing key is in the key folder or the
// setup file (the file may be the only record of one), and for a signing_key_pub that is not an account public key.
func TestInitKeepsAConfigJSONThatRecordsASigningKey(t *testing.T) {
	for name, c := range map[string]struct{ old, want string }{
		"not json":                  {"{ this is not json", "is not JSON, so it may name a signing key"},
		"bad signing pub":           {`{"signing_key_pub": "not an account key"}`, "is not an account public key"},
		"signing pub type":          {`{"signing_key_pub": 12}`, "signing_key_pub"},
		"bad signing pub and owner": {`{"owner": 7, "signing_key_pub": "x"}`, "is not an account public key"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newApplyEnv(t)
			a := newIniter(t, e)
			cfgPath := filepath.Join(a.env["MASH_CONFIG_DIR"], "config.json")
			writeOld(t, cfgPath, c.old)
			before := tree(t, a.root)
			out, errb, code := a.init()
			if code == 0 || !strings.Contains(flat(errb), c.want) {
				t.Errorf("%d\n%s\n%s", code, out, errb)
			}
			sameTree(t, before, tree(t, a.root))
		})
	}
}

// A setting of the wrong type does not lose the signing key config.json records: with signing.nk and signing.pub gone and
// no signing_key in the setup file, init refuses as it does for a file it can read.
func TestInitKeepsSigningPubBesideAWrongType(t *testing.T) {
	e := newApplyEnv(t)
	a := newIniter(t, e)
	cfgPath := filepath.Join(a.env["MASH_CONFIG_DIR"], "config.json")
	ak, err := nkeys.CreateAccount()
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := ak.PublicKey()
	writeOld(t, cfgPath, `{"owner": 7, "signing_key_pub": "`+pub+`"}`)
	out, errb, code := a.init()
	if code == 0 || !strings.Contains(flat(errb), "signing.nk and signing.pub are missing") || len(bakFiles(t, cfgPath)) != 0 {
		t.Errorf("%d\n%s\n%s", code, out, errb)
	}
}

// A dry run says what it would do and makes no backup.
func TestInitDryRunMakesNoBackup(t *testing.T) {
	e := newApplyEnv(t)
	a := newIniter(t, e)
	cfgPath := filepath.Join(a.env["MASH_CONFIG_DIR"], "config.json")
	writeOld(t, cfgPath, `{"owner": 7}`)
	a.setupPath()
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
