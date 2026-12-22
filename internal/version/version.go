// Package version holds the release version, overridden at release by ldflags.
package version

import (
	"regexp"
	"runtime/debug"
)

// devVersion is what a build from a checkout says. Smrit refuses an import
// from a version older than its floor and ignores the suffix, so the number
// here moves with each release that raises it.
const devVersion = "0.2.0-dev"

// Version is the CLI version. The release build sets it with ldflags; a
// `go install` of a release takes it from the module version Go records.
var Version = devVersion

var release = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

func init() {
	if info, ok := debug.ReadBuildInfo(); ok {
		Version = resolve(Version, info.Main.Version)
	}
}

func resolve(stamped, module string) string {
	if stamped == devVersion && release.MatchString(module) {
		return module[1:]
	}
	return stamped
}
