package mash

import (
	"runtime/debug"
	"testing"

	"github.com/bogworks/mash/internal/endpoint"
)

func TestModuleBuild(t *testing.T) {
	const dev = endpoint.DevVersion
	revision := []debug.BuildSetting{{Key: "vcs.revision", Value: "abc123"}, {Key: "vcs.modified", Value: "true"}}
	main := func(v string) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Path: modulePath, Version: v}, Settings: revision}
	}
	dep := func(deps ...*debug.Module) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Path: "example.com/program", Version: "v9.9.9"},
			Deps: deps, Settings: revision}
	}
	us := func(v string, replace *debug.Module) *debug.Module {
		return &debug.Module{Path: modulePath, Version: v, Replace: replace}
	}
	other := &debug.Module{Path: "example.com/other", Version: "v2.0.0"}
	for _, c := range []struct {
		name            string
		bi              *debug.BuildInfo
		version, commit string
	}{
		{"no build info", nil, dev, ""},
		{"main", main("v0.7.0"), "0.7.0", "abc123+dirty"},
		{"main devel", main("(devel)"), dev, "abc123+dirty"},
		{"main without a version", main(""), dev, "abc123+dirty"},
		{"dependency", dep(other, us("v0.7.1", nil)), "0.7.1", ""},
		{"untagged dependency", dep(us("v0.7.2-0.20261226000000-0123456789ab", nil)),
			"0.7.2-0.20261226000000-0123456789ab", ""},
		{"replaced by a version", dep(us("v0.7.0", &debug.Module{Path: "example.com/fork", Version: "v0.7.3"})),
			"0.7.3", ""},
		{"replaced by a folder", dep(us("v0.7.0", &debug.Module{Path: "../mash"})), dev, ""},
		{"not in the program", dep(other), dev, ""},
	} {
		if version, commit := moduleBuild(c.bi); version != c.version || commit != c.commit {
			t.Errorf("%s: %q %q, want %q %q", c.name, version, commit, c.version, c.commit)
		}
	}
}
