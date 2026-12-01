package wealthfolio

import (
	"os"
	"regexp"
	"testing"
)

func TestVerifiedVersions(t *testing.T) {
	vs := VerifiedVersions()
	if len(vs) == 0 {
		t.Fatal("no verified version")
	}
	for _, v := range vs {
		if !Verified(v) || CompareVersions(v, MinVersion) < 0 {
			t.Errorf("verified version %s: Verified=%v, below MinVersion", v, Verified(v))
		}
	}
	if Verified("99.0.0") || Verified("") {
		t.Error("an unlisted version is verified")
	}
}

// Every Wealthfolio image the project runs or tests against is a verified
// version, so a version bump cannot skip the contract suite.
func TestPinnedImagesAreVerified(t *testing.T) {
	image := regexp.MustCompile(`wealthfolio/wealthfolio:([0-9][0-9.]*)`)
	for _, f := range []string{"../../deploy/compose.yaml", "../../.github/workflows/ci.yml", "wfcontract/container.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		ms := image.FindAllStringSubmatch(string(b), -1)
		if len(ms) == 0 {
			t.Errorf("%s pins no Wealthfolio image", f)
		}
		for _, m := range ms {
			if !Verified(m[1]) {
				t.Errorf("%s pins Wealthfolio %s, which is not in versions.txt", f, m[1])
			}
		}
	}
}
