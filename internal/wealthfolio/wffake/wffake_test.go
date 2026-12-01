package wffake

import (
	"net/http/httptest"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfcontract"
)

func dial(t *testing.T) *wfcontract.Client {
	t.Helper()
	srv := httptest.NewServer(New())
	t.Cleanup(srv.Close)
	c, err := wfcontract.Dial(srv.URL, "pw")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The fake passes the same scenarios as the real Wealthfolio.
func TestFakeFollowsTheFacts(t *testing.T) { wfcontract.Facts(t, dial(t)) }

// The fake's responses have the shapes recorded from the real Wealthfolio.
func TestFakeHasTheRecordedShapes(t *testing.T) {
	wfcontract.CheckSchema(t, wfcontract.Shapes(t, dial(t)), wfcontract.SchemaFile("../wfcontract", "3.13.1"))
}
