// Package version holds the version this build reports and the revision it was built from. It imports only the
// standard library, so a program can name its version without linking the rest of mash.
package version

import (
	"runtime/debug"
	"sync"
)

// DevVersion is what an unstamped build reports. It is valid SemVer because the SAP service (micro.AddService)
// refuses anything else as its version.
const DevVersion = "0.0.0-dev"

// Version is the mash version, reported as the SAP service version. A release build stamps it by ldflag; everything
// else reads and writes it through CurrentVersion and SetVersion, which are synchronized (live sessions read it
// while a command may resolve it).
var Version = DevVersion

var versionMu sync.RWMutex

// CurrentVersion is the version to report.
func CurrentVersion() string {
	versionMu.RLock()
	defer versionMu.RUnlock()
	return Version
}

// SetVersion replaces it (done once, at startup, when the module version or build info resolves it).
func SetVersion(v string) {
	versionMu.Lock()
	Version = v
	versionMu.Unlock()
}

// BuildRevision is the commit a binary was built from: the ldflag value, else the VCS revision go build stamped (with
// "+dirty" for a modified tree), else "".
func BuildRevision(ldflags string, bi *debug.BuildInfo) string {
	rev := ldflags
	if rev == "" && bi != nil {
		modified := false
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				modified = s.Value == "true"
			}
		}
		if rev != "" && modified {
			rev += "+dirty"
		}
	}
	return rev
}
