package release

import (
	"os"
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
	if !slices.Equal(Binaries(), want) || buildToolchain != Toolchain {
		t.Errorf("%s %v", buildToolchain, Binaries())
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
