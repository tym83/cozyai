// Package version carries the build version, set by -ldflags at image
// build time.
package version

// Version is "v<semver>" for tagged releases, "sha-<commit>" for main builds
// and "dev" for local builds.
var Version = "dev"
