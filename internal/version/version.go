// Package version holds the build version, set at build time with
// -ldflags "-X github.com/voidgrid/voidgrid-stack/internal/version.Version=<tag>".
package version

// Version is the release tag the binary was built from, or "dev".
var Version = "dev"
