package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/testenv"
)

const oldAPI = `const Task Kind = "task"
func (*Endpoint) Send(ctx context.Context) error
func Open() (*Endpoint, error)
type Endpoint struct
type Mail struct
field Mail.Number uint64
field Mail.Text string
`

// apiRepo is a repository with the tag v0.1.0 at a tree that has the list old ("": none), and the tree now with list
// ("": none).
func apiRepo(t *testing.T, old, list string) string {
	t.Helper()
	root := tree(t, map[string]string{"README.md": "x\n"})
	git := func(args ...string) {
		t.Helper()
		if out, err := testenv.RunGit(append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgSign=false", "-c", "tag.gpgSign=false"}, args...)...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(content string) {
		t.Helper()
		p := filepath.Join(root, apiList)
		if content == "" {
			return
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write(old)
	git("add", "-A")
	git("commit", "-q", "-m", "one")
	git("tag", "v0.1.0")
	write(list)
	return root
}

func TestCheckAPI(t *testing.T) {
	added := oldAPI + "field Mail.Key string\nfunc (*Endpoint) Close() error\nfunc OptionsFromEnv() (Options, error)\ntype Box[T any] struct\nfunc (*Box[T]) Get() T\n"
	changed := strings.NewReplacer("Send(ctx context.Context) error", "Send(ctx context.Context, to string) error",
		`"task"`, `"job"`, "type Mail struct", "type Mail struct\nfield Mail embeds inner").Replace(oldAPI)
	for _, c := range []struct {
		name, old, now, prev, notes string
		want                        []string // the names reported
	}{
		{"nothing new", oldAPI, oldAPI, "v0.1.0", "Nothing.", nil},
		{"the order means nothing", oldAPI, "type Mail struct\n" + strings.Replace(oldAPI, "type Mail struct\n", "", 1), "v0.1.0", "Nothing.", nil},
		{"a removed name", oldAPI, strings.Replace(oldAPI, "field Mail.Text string\n", "", 1), "v0.1.0", "Nothing.", nil},
		{"added", oldAPI, added, "v0.1.0", "Nothing.", []string{"Box", "Box.Get", "Endpoint.Close", "Mail.Key", "OptionsFromEnv"}},
		{"added and named", oldAPI, added, "v0.1.0", "`Box`, `Box.Get`, `Endpoint.Close()`, `Mail.Key` and `mash.OptionsFromEnv`.", nil},
		{"changed", oldAPI, changed, "v0.1.0", "Nothing.", []string{"Endpoint.Send", "Mail", "Task"}},
		{"a name in plain words is not named", oldAPI, oldAPI + "func Close()\n", "v0.1.0", "Close the program. `Closed` and `Endpoint.Close`.", []string{"Close"}},
		{"the tag has no list", "", oldAPI, "v0.1.0", "`Open`", []string{"Endpoint", "Endpoint.Send", "Mail", "Mail.Number", "Mail.Text", "Task"}},
		{"no previous release", oldAPI, oldAPI, "", "`Open` `Endpoint` `Endpoint.Send` `Mail` `Mail.Number` `Task`", []string{"Mail.Text"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := apiRepo(t, c.old, c.now)
			notes := filepath.Join(t.TempDir(), "notes.md")
			if err := os.WriteFile(notes, []byte(c.notes+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			code, out, errs := cli("check-api", notes, "--prev", c.prev, "--root", root)
			var got []string
			for _, line := range strings.Split(out, "\n") {
				if _, rest, ok := strings.Cut(line, "the public name `"); ok {
					name, _, _ := strings.Cut(rest, "`")
					got = append(got, name)
				}
			}
			want := 0
			if len(c.want) > 0 {
				want = 1
			}
			if code != want || strings.Join(got, " ") != strings.Join(c.want, " ") {
				t.Fatalf("got exit %d and %q, want %d and %q\n%s%s", code, got, want, c.want, out, errs)
			}
		})
	}
}

func TestCheckAPIFailsClosed(t *testing.T) {
	notes := filepath.Join(t.TempDir(), "notes.md")
	if err := os.WriteFile(notes, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, old, now string
		args           []string
		want           string
	}{
		{"no list", oldAPI, "", []string{"--prev", "v0.1.0"}, "the list of exported names"},
		{"a line it cannot read", oldAPI, "something else\n", []string{"--prev", "v0.1.0"}, "cannot read the line"},
		{"an empty list", oldAPI, "\n", []string{"--prev", "v0.1.0"}, "lists no name"},
		{"no such tag", oldAPI, oldAPI, []string{"--prev", "v9.9.9"}, "git ls-tree"},
		{"no --prev", oldAPI, oldAPI, nil, "check-api takes"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := apiRepo(t, c.old, c.now)
			if c.now == "" {
				root = tree(t, nil)
			}
			code, out, errs := cli(append([]string{"check-api", notes, "--root", root}, c.args...)...)
			if code != 2 || !strings.Contains(errs, c.want) {
				t.Fatalf("got exit %d %q %q, want 2 and %q", code, out, errs, c.want)
			}
		})
	}
}

// The list this repository has is read line for line.
func TestCheckAPIReadsTheRepositorysList(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", apiList))
	if err != nil {
		t.Fatal(err)
	}
	names, err := apiNames(string(b))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d names", len(names))
}
