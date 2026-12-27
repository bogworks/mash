package release

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestAsReleasedFollowsTheGivenSourcesAndRestores(t *testing.T) {
	build := []byte("package release\nconst Toolchain = \"go1.20.1\"\nvar Programs = []string{\"mash\"}\n")
	checks := []byte("package release\nvar Targets = []Target{{\"darwin\", \"amd64\"}, {\"linux\", \"amd64\"}}\n")
	want := Binaries()
	restore, err := AsReleased(build, checks)
	if err != nil {
		t.Fatal(err)
	}
	got := Binaries()
	env := buildEnv(nil, "", "")
	restore()
	if len(got) != 2 || got[0].AssetName() != "mash-darwin-amd64" || got[1].AssetName() != "mash-linux-amd64" {
		t.Errorf("binaries: %v", got)
	}
	if !slices.Contains(env, "GOTOOLCHAIN=go1.20.1") {
		t.Errorf("env: %v", env)
	}
	if !slices.Equal(Binaries(), want) || !slices.Contains(buildEnv(nil, "", ""), "GOTOOLCHAIN="+Toolchain) {
		t.Error("not restored")
	}
}

// This checkout's own sources are readable and declare what is compiled in, so a release made from them re-verifies.
func TestAsReleasedReadsTheseSources(t *testing.T) {
	build, checks := readSource(t, "build.go"), readSource(t, "checks.go")
	want := Binaries()
	restore, err := AsReleased(build, checks)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if !slices.Equal(Binaries(), want) || buildToolchain != Toolchain || buildVersionVar != VersionVar {
		t.Errorf("%s %v %s", buildToolchain, Binaries(), buildVersionVar)
	}
}

func TestAsReleasedRefusesWhatItCannotRead(t *testing.T) {
	build, checks := string(readSource(t, "build.go")), string(readSource(t, "checks.go"))
	for name, src := range map[string][2]string{
		"no toolchain":  {strings.Replace(build, "const Toolchain", "const Other", 1), checks},
		"odd toolchain": {strings.Replace(build, "\""+Toolchain+"\"", "\"auto\"", 1), checks},
		"no programs":   {strings.Replace(build, "var Programs", "var Other", 1), checks},
		"no targets":    {build, strings.Replace(checks, "var Targets", "var Other", 1)},
		"not Go":        {build, "{"},
	} {
		if restore, err := AsReleased([]byte(src[0]), []byte(src[1])); err == nil {
			restore()
			t.Errorf("%s: accepted", name)
		}
	}
}

// A release stamps the variable its own build.go declares; one that declares none stamped internal/endpoint's.
func TestAsReleasedStampsTheVariableTheReleaseDeclares(t *testing.T) {
	checks := readSource(t, "checks.go")
	old := "package release\nconst Toolchain = \"go1.20.1\"\nvar Programs = []string{\"mash\"}\n"
	flags := func() string { return strings.Join(BuildFlags("0.1.0", "abc123"), " ") }
	for src, want := range map[string]string{
		old: "-X github.com/bogworks/mash/internal/endpoint.Version=0.1.0 ",
		old + "const VersionVar = \"github.com/bogworks/mash/internal/other.V\"\n": "-X github.com/bogworks/mash/internal/other.V=0.1.0 ",
	} {
		restore, err := AsReleased([]byte(src), checks)
		if err != nil {
			t.Fatal(err)
		}
		got := flags()
		restore()
		if !strings.Contains(got, want) {
			t.Errorf("flags %q lack %q", got, want)
		}
		if now := flags(); !strings.Contains(now, "-X "+VersionVar+"=0.1.0 ") {
			t.Errorf("not restored: %q", now)
		}
	}
	if restore, err := AsReleased([]byte(old+"const VersionVar = \"main.v -s\"\n"), checks); err == nil {
		restore()
		t.Error("a VersionVar that is not a variable of mash was accepted")
	}
}

// A VersionVar the reader cannot take is refused, never taken for absent.
func TestAsReleasedRefusesAVersionVarInAFormItCannotRead(t *testing.T) {
	checks := readSource(t, "checks.go")
	old := "package release\nconst Toolchain = \"go1.20.1\"\nvar Programs = []string{\"mash\"}\n"
	const v = "\"github.com/bogworks/mash/internal/version.Version\""
	for _, d := range []string{
		"const VersionVar, Other = " + v + ", \"x\"\n",
		"const (\n\tOther, VersionVar = \"x\", " + v + "\n)\n",
		"const (\n\tOther = " + v + "\n\tVersionVar\n)\n",
		"var VersionVar string\n",
	} {
		if restore, err := AsReleased([]byte(old+d), checks); err == nil {
			restore()
			t.Errorf("accepted: %q", d)
		}
		if buildVersionVar != VersionVar || buildToolchain != Toolchain {
			t.Fatalf("%q: declarations changed", d)
		}
	}
}

// BuildCmd stamps the variable the source being built declares, not this checkout's.
func TestBuildCmdStampsTheVariableTheSourceDeclares(t *testing.T) {
	const head = "package release\nconst Toolchain = \"" + Toolchain + "\"\n"
	for name, c := range map[string]struct{ buildGo, want string }{ // want "": an error
		"declared":   {head + "const VersionVar = \"github.com/bogworks/mash/internal/version.Version\"\n", "7.8.9 dev"},
		"absent":     {head, "dev 7.8.9"},
		"no file":    {"", ""},
		"not Go":     {"{", ""},
		"unreadable": {head + "const VersionVar, Other = \"a\", \"b\"\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			src := t.TempDir()
			files := map[string]string{
				"go.mod":                 "module github.com/bogworks/mash\n\ngo 1.27\n",
				"internal/version/v.go":  "package version\n\nvar Version = \"dev\"\n",
				"internal/endpoint/v.go": "package endpoint\n\nvar Version = \"dev\"\n",
				"cmd/mash/main.go": "package main\n\nimport (\n\t\"fmt\"\n\n\t\"github.com/bogworks/mash/internal/endpoint\"\n" +
					"\t\"github.com/bogworks/mash/internal/version\"\n)\n\nfunc main() { fmt.Print(version.Version, \" \", endpoint.Version) }\n",
			}
			if c.buildGo != "" {
				files["internal/release/build.go"] = c.buildGo
			}
			for f, body := range files {
				p := filepath.Join(src, f)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			out := filepath.Join(t.TempDir(), "mash")
			_, err := BuildCmd(context.Background(), src, out, "", "", "7.8.9", "abc123", "mash")
			if c.want == "" {
				if err == nil {
					t.Fatal("built")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, err := exec.Command(out).Output(); err != nil || string(got) != c.want {
				t.Fatalf("%q %v, want %q", got, err, c.want)
			}
		})
	}
}

// BuildCmd builds with the toolchain the source declares, and refuses a source that declares none it can read.
func TestBuildCmdTakesTheToolchainTheSourceDeclares(t *testing.T) {
	t.Setenv("GOPROXY", "off") // the toolchain that does not exist is never looked for on a network
	for name, c := range map[string]struct{ decl, want string }{
		"another":    {"const Toolchain = \"go1.999.0\"\n", "go1.999.0"},
		"absent":     {"", "no readable Toolchain"},
		"not a pin":  {"const Toolchain = \"auto\"\n", "no readable Toolchain"},
		"two names":  {"const Toolchain, Other = \"go1.20.1\", \"x\"\n", "no readable Toolchain"},
		"not quoted": {"const Toolchain = other\n", "no readable Toolchain"},
	} {
		t.Run(name, func(t *testing.T) {
			src := t.TempDir()
			writeBuildGo(t, src, "package release\n"+c.decl)
			if err := os.WriteFile(filepath.Join(src, "go.mod"), []byte("module github.com/bogworks/mash\n\ngo 1.27\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := BuildCmd(context.Background(), src, filepath.Join(t.TempDir(), "mash"), "", "", "7.8.9", "abc123", "mash")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want an error naming %q, got %v", c.want, err)
			}
		})
	}
}

// Every go command of a build, the module checks as much as the compile, runs under the toolchain the source declares.
func TestBuildCmdRunsEveryGoCommandUnderTheDeclaredToolchain(t *testing.T) {
	bin, src := t.TempDir(), t.TempDir()
	calls := filepath.Join(bin, "calls")
	// A go that records each call's toolchain and, for a build, creates what -o names.
	fake := "#!/bin/sh\ncase \"$1\" in mod) c=\"$1 $2\" ;; *) c=$1 ;; esac\necho \"$GOTOOLCHAIN $c\" >> '" + calls + "'\n" +
		"o=\nfor a; do [ \"$o\" = -o ] && : > \"$a\"; o=$a; done\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeBuildGo(t, src, "package release\nconst Toolchain = \"go1.999.0\"\n")
	if _, err := BuildCmd(context.Background(), src, filepath.Join(t.TempDir(), "mash"), "", "", "7.8.9", "abc123", "mash"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if want := "go1.999.0 mod download\ngo1.999.0 mod verify\ngo1.999.0 build\n"; string(got) != want {
		t.Errorf("go was called as\n%swant\n%s", got, want)
	}
}

// A ".." after a symlink goes up from where the link leads, so the declarations are read from that tree.
func TestSourceBuildReadsTheTreeTheFilesystemNames(t *testing.T) {
	root := t.TempDir()
	named, lexical := filepath.Join(root, "far", "src"), filepath.Join(root, "near", "src")
	writeBuildGo(t, named, "package release\nconst Toolchain = \"go1.20.1\"\n")
	writeBuildGo(t, lexical, "package release\nconst Toolchain = \"go1.21.1\"\n")
	if err := os.MkdirAll(filepath.Join(root, "far", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "near", "link")
	if err := os.Symlink(filepath.Join(root, "far", "deep"), link); err != nil {
		t.Fatal(err)
	}
	tc, _, err := SourceBuild(link+"/../src", "7.8.9", "abc123")
	if err != nil || tc != "go1.20.1" {
		t.Fatalf("%q %v, want go1.20.1", tc, err)
	}
}

func writeBuildGo(t *testing.T, src, body string) {
	t.Helper()
	p := filepath.Join(src, "internal", "release", "build.go")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The names become parts of output paths, so anything but a plain name is refused and nothing changes.
func TestAsReleasedRefusesNamesThatAreNotPlain(t *testing.T) {
	want := Binaries()
	for _, bad := range []string{"..", "a/b", `a\b`, ""} {
		q := strconv.Quote(bad)
		for where, d := range map[string][3]string{
			"program": {q, `"linux"`, `"amd64"`},
			"GOOS":    {`"mash"`, q, `"amd64"`},
			"GOARCH":  {`"mash"`, `"linux"`, q},
		} {
			build := "package release\nconst Toolchain = \"go1.20.1\"\nvar Programs = []string{\"mash\", " + d[0] + "}\n"
			checks := "package release\nvar Targets = []Target{{\"linux\", \"arm64\"}, {" + d[1] + ", " + d[2] + "}}\n"
			if restore, err := AsReleased([]byte(build), []byte(checks)); err == nil {
				restore()
				t.Errorf("%s %q: accepted", where, bad)
			}
			if !slices.Equal(Binaries(), want) || buildToolchain != Toolchain {
				t.Fatalf("%s %q: declarations changed", where, bad)
			}
		}
	}
}

func readSource(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
