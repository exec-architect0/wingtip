// Package version carries the wingtip version string. CI stamps it with
// -ldflags "-X .../version.Build=tag"; local builds default to 0.0.0-dev.
package version

// Build is the semantic version of this binary. Overridden at build time.
var Build = "0.0.0-dev"

// UserAgent is used for outbound HTTP requests (GitHub API, model servers).
func UserAgent() string { return "wingtip/" + Build }
