package mash

import (
	"runtime/debug"
	"strings"

	"github.com/bogworks/mash/internal/endpoint"
)

const modulePath = "github.com/bogworks/mash"

// moduleBuild is the version of this module in the program that bi describes, without its "v", and its commit. The
// module is found by its path: the main module, else a dependency, or what replaces that dependency. The version is
// endpoint.DevVersion when bi is nil, has no such module, or names no version for it. The commit is known only when
// this is the main module, since the build stamps that one's revision alone.
func moduleBuild(bi *debug.BuildInfo) (version, commit string) {
	if bi == nil {
		return endpoint.DevVersion, ""
	}
	if bi.Main.Path == modulePath {
		return moduleVersion(bi.Main.Version), endpoint.BuildRevision("", bi)
	}
	for _, d := range bi.Deps {
		if d.Path != modulePath {
			continue
		}
		if d.Replace != nil { // what was built
			d = d.Replace
		}
		return moduleVersion(d.Version), ""
	}
	return endpoint.DevVersion, ""
}

func moduleVersion(v string) string {
	if v == "" || v == "(devel)" {
		return endpoint.DevVersion
	}
	return strings.TrimPrefix(v, "v")
}
