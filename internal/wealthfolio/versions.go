package wealthfolio

import (
	_ "embed"
	"strings"
)

//go:embed versions.txt
var versionsTxt string

// VerifiedVersions lists the Wealthfolio versions the contract suite passed
// against. Other versions still work; they are reported as unverified.
func VerifiedVersions() []string {
	var out []string
	for _, line := range strings.Split(versionsTxt, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

// Verified reports whether version is one the contract suite passed against.
func Verified(version string) bool {
	for _, v := range VerifiedVersions() {
		if v == version {
			return true
		}
	}
	return false
}
