package main

import "runtime/debug"

// Build metadata. GoReleaser overrides these via -ldflags -X at release time
// (see .goreleaser.yaml). For `go install ...@vX.Y.Z` builds they stay empty
// and versionString falls back to the module version the Go toolchain stamps
// into the build info, so both distribution paths report a real version.
var (
	version = ""
	commit  = ""
	date    = ""
)

// baseVersion is the build's version: the stamped one, else the module
// version the toolchain recorded, else "dev".
func baseVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "dev"
}

// versionString renders the golem build identity printed by -version.
func versionString() string {
	out := "golem " + baseVersion()
	if commit != "" {
		out += " (" + commit + ")"
	}
	if date != "" {
		out += " built " + date
	}
	return out
}
