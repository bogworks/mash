package config

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestClean(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"plain text é ü 日本", "plain text é ü 日本"},
		{"a\x1b[2Kb", `a\x1b[2Kb`},
		{"a\rb\nc\td", `a\x0db\x0ac\x09d`},
		{"x\x7fy", `x\x7fy`},
		{"x\u009by", `x\u009by`},
		{"bad\xffbyte", `bad\xffbyte`},
	} {
		if got := Clean(c.in); got != c.want {
			t.Errorf("Clean(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	long := Clean(strings.Repeat("a", 1000))
	if long != strings.Repeat("a", CleanMax)+"..." {
		t.Fatalf("long: %d bytes", len(long))
	}
	if Clean(strings.Repeat("a", CleanMax)) != strings.Repeat("a", CleanMax) {
		t.Fatal("exactly the cap must be unchanged")
	}
}

func TestRedactURL(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"nats://user:pass@host:4222", "nats://***@host:4222"},
		{"tls://tok@host", "tls://***@host"},
		{"tls://host:4222", "tls://host:4222"},
		{"host:4222", "host:4222"},
		{"nats://u:p@ss@host/path@x", "nats://***@x"},
		{"nats://u:p%zz@host", "nats://***@host"},
		{"nats://host/a@b", "nats://***@b"},
		{"", ""},
		{"user:pass@h:4222", "***@h:4222"},
		{"tok@h", "***@h"},
		{"h:4222", "h:4222"},
		{"h:4222/a@b", "***@b"},
		{"u:p@h?x=y@z", "***@z"},
		{"nats://u:p@h,u2:p2@h2", "nats://***@h2"},
		{"h1:4222, u:p@h2:4222,tok@h3", "***@h3"},
		{"tls://bob:FAKE/PW@b.example:4222", "tls://***@b.example:4222"},
		{"tls://bob:FAKE?PW@b.example:4222", "tls://***@b.example:4222"},
		{"tls://bob:FAKE#PW@b.example:4222", "tls://***@b.example:4222"},
		{"tls://bob:FAKE@PW@b.example:4222", "tls://***@b.example:4222"},
		{"bob:FAKE/PW@b.example:4222", "***@b.example:4222"},
		{"tls://bob:FAKE/PW@b.example:4222,tls://c.example:4222", "tls://***@b.example:4222,tls://c.example:4222"},
		{"tls://bob:FAKE,PW@b.example:4222", "tls://***@b.example:4222"},
		{"bob:FAKE://PW@b.example:4222", "***@b.example:4222"},
		{" TLS://u:p@h", " TLS://***@h"},
		{"tls://c.example:4222/path?x=1#f", "tls://c.example:4222/path?x=1#f"},
	} {
		if got := RedactURL(c.in); got != c.want {
			t.Errorf("RedactURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if !HasUserinfo("u:p@h:4222") || !HasUserinfo("a:1,tok@b:2") || HasUserinfo("a:1,b:2") {
		t.Fatal("HasUserinfo scheme-less")
	}
	e := RedactErr(errors.New("dial u:p@h:4222: refused; dial tok@h2: refused"), "u:p@h:4222,tok@h2")
	if strings.Contains(e.Error(), "u:p") || strings.Contains(e.Error(), "tok") {
		t.Fatalf("RedactErr leaks: %v", e)
	}
	if e := RedactErr(errors.New("dial u:p@h:4222"), "u:p@h:4222"); strings.Contains(e.Error(), "u:p") {
		t.Fatalf("RedactErr leaks: %v", e)
	}
	for _, u := range []string{"tls://bob:FAKE/PW@b.example:4222", "tls://bob:FAKE?PW@b.example:4222", "tls://bob:FAKE#PW@b.example:4222"} {
		_, perr := url.Parse(u)
		if perr == nil {
			t.Fatalf("url.Parse(%q) accepted", u)
		}
		for _, in := range []error{perr, fmt.Errorf("connect: %w", perr), errors.New("dial " + u + ": refused")} {
			if got := RedactErr(in, u).Error(); strings.Contains(got, "FAKE") || strings.Contains(got, "PW") {
				t.Errorf("RedactErr(%q) leaks: %s", u, got)
			}
		}
	}
	if !HasUserinfo("nats://u:p@h") || !HasUserinfo("nats://u:p%zz@h") || HasUserinfo("tls://h:4222") {
		t.Fatal("HasUserinfo")
	}
}

func TestRelativePathsResolveAgainstConfigDir(t *testing.T) {
	home := t.TempDir()
	writeFile(t, home, `{"servers":"tls://x:4222","admin_creds":"admin.creds","ca":"ca.pem","tls_cert":"c.pem","tls_key":"k.pem"}`)
	t.Chdir(t.TempDir())
	c, err := load(envOf(nil), home)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".config", "mash")
	if c.AdminCreds != filepath.Join(dir, "admin.creds") || c.TLSCA != filepath.Join(dir, "ca.pem") ||
		c.TLSCert != filepath.Join(dir, "c.pem") || c.TLSKey != filepath.Join(dir, "k.pem") {
		t.Fatalf("got %q %q %q %q", c.AdminCreds, c.TLSCA, c.TLSCert, c.TLSKey)
	}
}

func TestAbsolutePathsKept(t *testing.T) {
	home := t.TempDir()
	writeFile(t, home, `{"servers":"tls://x:4222","admin_creds":"/etc/a.creds","ca":"/etc/ca.pem"}`)
	c, err := load(envOf(nil), home)
	if err != nil {
		t.Fatal(err)
	}
	if c.AdminCreds != "/etc/a.creds" || c.TLSCA != "/etc/ca.pem" {
		t.Fatalf("got %q %q", c.AdminCreds, c.TLSCA)
	}
}

// A config.json anyone can write is warned about, once, with the fix, and it loads (decision 330).
func TestWorldWritableConfigWarns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix modes")
	}
	for _, c := range []struct {
		mode os.FileMode
		warn bool
	}{{0o600, false}, {0o644, false}, {0o664, false}, {0o666, true}, {0o602, true}} {
		var out bytes.Buffer
		old := Warnf
		Warnf = NewOnceWarner(&out)
		t.Cleanup(func() { Warnf = old })
		home := t.TempDir()
		writeFile(t, home, `{"servers":"tls://x:4222"}`)
		p := filepath.Join(home, ".config", "mash", "config.json")
		if err := os.Chmod(p, c.mode); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ { // loading twice warns once
			if _, err := load(envOf(nil), home); err != nil {
				t.Errorf("mode %04o: %v", c.mode, err)
			}
		}
		got := out.String()
		if c.warn {
			if !strings.HasPrefix(got, "warning: "+p+" has mode") || !strings.Contains(got, "chmod go-w "+p) || strings.Count(got, "\n") != 1 {
				t.Errorf("mode %04o: want one warning with a chmod hint, got %q", c.mode, got)
			}
		} else if got != "" {
			t.Errorf("mode %04o: unexpected warning %q", c.mode, got)
		}
	}
}
