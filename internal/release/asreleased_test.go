package release

import (
	"os"
	"slices"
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

func readSource(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
