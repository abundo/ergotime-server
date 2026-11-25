// Package version is the server build identity.
//
// Base is the release number. scripts/version.sh reads the Base line.
// A clean checkout of the tag vBase is that number alone. Every other
// build appends "+" and the git SHA-1, and ".dirty" when the worktree
// has changes. The Makefile, install.py, and CI pass that string with
// -ldflags. A build that skips the stamp uses Base plus the VCS facts
// the Go tool recorded.
package version

import (
	"runtime/debug"
	"strings"
)

// Base is the release number. scripts/version.sh reads this line.
const Base = "1.1.0"

// Version is set with -X at build time. Empty means derive it.
var Version string

// String returns the stamped version, or Base plus the recorded git SHA-1.
func String() string {
	if v := strings.TrimSpace(Version); v != "" {
		return v
	}
	revision, modified := readVCS()
	return Format(Base, revision, modified)
}

// Format builds the version string. An empty revision means the SHA-1
// was not available.
func Format(base, revision string, modified bool) string {
	if revision == "" {
		return base + "+unknown"
	}
	if modified {
		return base + "+" + revision + ".dirty"
	}
	return base + "+" + revision
}

func readVCS() (revision string, modified bool) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "", false
	}
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}
	return revision, modified
}
