package cli

import (
	"runtime/debug"

	"github.com/datapointchris/goselfupdate"
)

// version is set at build time with -ldflags. buildVersion reports what the
// running binary is, falling back to the module version where none was set.
var version = "dev"

// buildVersion reports the running binary's version. `go install
// github.com/datapointchris/ypl/cli@<tag>` applies no ldflags, but it stamps the
// module version into the build info, so without this fallback every copy
// installed that way reports dev and the update check refuses to run on it.
func buildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return version
	}
	return resolveVersion(version, info.Main.Version)
}

// resolveVersion is the stamped version where one was set, else the module
// version where it is a plain vX.Y.Z release. A local `go build` stamps a
// VCS pseudo-version such as v1.6.1-0.20260724161156-2c04703+dirty, which is
// valid semver but no release, so it is passed over. The leading v stays,
// because a release build stamps the tag's v1.2.3 and both routes print the
// same string.
func resolveVersion(stamped, module string) string {
	if stamped != "dev" && stamped != "" {
		return stamped
	}
	if !goselfupdate.IsReleaseVersion(module) {
		return stamped
	}
	return module
}
