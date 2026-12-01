// Package version holds the build information, set with -ldflags at release time.
package version

// Version is the SemVer of the runner. "dev" for local builds.
var Version = "dev"

// Commit is the git commit the binary was built from.
var Commit = "unknown"

// Layout is the repository layout version written to recovery.json. Every
// runner release reads every older layout (see testdata/fixtures).
const Layout = 1
