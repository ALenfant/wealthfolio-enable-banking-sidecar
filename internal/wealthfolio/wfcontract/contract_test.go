//go:build contract

package wfcontract

import (
	"net/http"
	"testing"
)

func dialReal(t *testing.T) *Client {
	t.Helper()
	c, err := Dial(Start(t), Password)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestFacts pins the Wealthfolio behaviours the write guard relies on.
func TestFacts(t *testing.T) { Facts(t, dialReal(t)) }

// TestSchema compares the real server's response shapes with the ones
// recorded for its version.
func TestSchema(t *testing.T) {
	c := dialReal(t)
	var info struct {
		Version string `json:"version"`
	}
	if err := c.Do(http.MethodGet, "/app/info", nil, &info); err != nil {
		t.Fatal(err)
	}
	CheckSchema(t, Shapes(t, c), SchemaFile(".", info.Version))
}
