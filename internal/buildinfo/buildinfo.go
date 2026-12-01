// Package buildinfo exposes the binary's version, set at build time with
// -ldflags "-X github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/buildinfo.Version=v1.2.3".
package buildinfo

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// Version is the release version; "dev" for local builds.
var Version = "dev"

// Commit is the source revision, set with -ldflags when VCS info is not
// embedded (e.g. Docker builds without the .git directory).
var Commit = ""

// String returns a human-readable version line.
func String() string {
	commit := "unknown"
	if Commit != "" {
		commit = Commit
	} else if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 7 {
				commit = s.Value[:7]
			}
		}
	}
	return fmt.Sprintf("wfeb %s (commit %s, %s)", Version, commit, runtime.Version())
}

// UserAgent is sent on outgoing HTTP requests.
func UserAgent() string {
	return "wealthfolio-enable-banking-sidecar/" + Version
}
