package enablebanking

import (
	"strings"
	"testing"
)

func TestAPIErrorShowsFullText(t *testing.T) {
	e := parseAPIError("GET", "/accounts/u/transactions", 422, []byte(`{"error":"ASPSP_ERROR","message":"Account blocked","detail":{"reason":"PSU not allowed"}}`))
	for _, want := range []string{"HTTP 422", "ASPSP_ERROR", "Account blocked", "PSU not allowed"} {
		if !strings.Contains(e.Error(), want) {
			t.Errorf("missing %q in %q", want, e.Error())
		}
	}
	// A string detail and no code.
	e = parseAPIError("GET", "/x", 401, []byte(`{"message":"Unauthorized","detail":"JWT expired"}`))
	if !strings.Contains(e.Error(), "Unauthorized") || !strings.Contains(e.Error(), "JWT expired") {
		t.Errorf("string detail: %q", e.Error())
	}
	// A body that is not JSON is shown as is.
	e = parseAPIError("GET", "/x", 401, []byte("<html>401 Authorization Required</html>"))
	if !strings.Contains(e.Error(), "401 Authorization Required") {
		t.Errorf("raw body: %q", e.Error())
	}
	// Bounded.
	e = parseAPIError("GET", "/x", 500, []byte(strings.Repeat("x", 5000)))
	if len(e.Error()) > 1200 {
		t.Errorf("unbounded: %d", len(e.Error()))
	}
}
