package app

import (
	"strings"
	"testing"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
)

func TestAppProblems(t *testing.T) {
	const cb = "https://wfeb.example/enablebanking/auth_callback"
	ok := &eb.Application{Name: "Home", Environment: "PRODUCTION", Active: true, RedirectURLs: []string{"https://other.example/cb", cb}}
	if p := AppProblems(ok, cb); len(p) != 0 {
		t.Fatalf("registered callback: %v", p)
	}
	missing := &eb.Application{Active: true, RedirectURLs: []string{"https://other.example/cb"}}
	p := strings.Join(AppProblems(missing, cb), "; ")
	if !strings.Contains(p, cb) || !strings.Contains(p, "https://other.example/cb") {
		t.Fatalf("missing callback: %q", p)
	}
	if p := strings.Join(AppProblems(&eb.Application{Active: true}, cb), "; "); !strings.Contains(p, "no redirect URL") {
		t.Fatalf("no redirect URLs: %q", p)
	}
	// Enable Banking compares redirect URLs exactly.
	if p := AppProblems(&eb.Application{Active: true, RedirectURLs: []string{cb + "/"}}, cb); len(p) != 1 {
		t.Fatalf("trailing slash: %v", p)
	}
	// Enable Banking ignores case in the host name only.
	if p := AppProblems(&eb.Application{Active: true, RedirectURLs: []string{"https://WFEB.Example/enablebanking/auth_callback"}}, cb); len(p) != 0 {
		t.Fatalf("host case: %v", p)
	}
	if p := AppProblems(&eb.Application{Active: true, RedirectURLs: []string{"https://wfeb.example/EnableBanking/auth_callback"}}, cb); len(p) != 1 {
		t.Fatalf("path case must still differ: %v", p)
	}
	if p := strings.Join(AppProblems(&eb.Application{RedirectURLs: []string{cb}}, cb), "; "); !strings.Contains(p, "not active") {
		t.Fatalf("inactive: %q", p)
	}
}
