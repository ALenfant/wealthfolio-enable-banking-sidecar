//go:build sandbox

// Live smoke tests against the Enable Banking API with a sandbox application:
//
//	WFEB_EB_SANDBOX_APP_ID=<uuid> WFEB_EB_SANDBOX_KEY=secrets/<uuid>.pem \
//	  go test -tags sandbox -v ./internal/enablebanking/
package enablebanking

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sandboxClient(t *testing.T) *Client {
	t.Helper()
	appID, keyPath := os.Getenv("WFEB_EB_SANDBOX_APP_ID"), os.Getenv("WFEB_EB_SANDBOX_KEY")
	if appID == "" || keyPath == "" {
		t.Skip("WFEB_EB_SANDBOX_APP_ID / WFEB_EB_SANDBOX_KEY not set")
	}
	if !filepath.IsAbs(keyPath) {
		keyPath = filepath.Join("..", "..", keyPath) // relative to the repo root
	}
	pemBytes, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ParsePrivateKey(pemBytes)
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{AppID: appID, PrivateKey: key})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSandboxApplicationAndASPSPs(t *testing.T) {
	c := sandboxClient(t)
	ctx := context.Background()
	app, err := c.Application(ctx)
	if err != nil {
		t.Fatalf("Application: %v", err)
	}
	t.Logf("application %q environment=%s active=%v redirects=%v", app.Name, app.Environment, app.Active, app.RedirectURLs)

	aspsps, err := c.ASPSPs(ctx, "FI")
	if err != nil {
		t.Fatalf("ASPSPs: %v", err)
	}
	if len(aspsps) == 0 {
		t.Fatal("no ASPSPs for FI")
	}
	for _, a := range aspsps[:min(5, len(aspsps))] {
		t.Logf("aspsp %q max_consent=%ds psu_headers=%v", a.Name, a.MaximumConsentValidity, a.RequiredPSUHeaders)
	}
}

// TestSandboxAccountData inspects the data a connected sandbox account
// returns (WFEB_EB_SANDBOX_UIDS: comma-separated account uids).
func TestSandboxAccountData(t *testing.T) {
	c := sandboxClient(t)
	uids := os.Getenv("WFEB_EB_SANDBOX_UIDS")
	if uids == "" {
		t.Skip("WFEB_EB_SANDBOX_UIDS not set")
	}
	ctx := context.Background()
	for _, uid := range strings.Split(uids, ",") {
		bal, err := c.Balances(ctx, uid, nil)
		if err != nil {
			t.Errorf("%s balances: %v", uid, err)
		} else {
			for _, b := range bal {
				t.Logf("%s balance %s %s %s ref=%s", uid, b.BalanceType, b.BalanceAmount.Amount, b.BalanceAmount.Currency, b.ReferenceDate)
			}
		}
		txs, pages, err := c.Transactions(ctx, uid, TransactionsQuery{DateFrom: "2000-01-01", Strategy: "longest"}, nil, nil)
		if err != nil {
			t.Errorf("%s transactions: %v", uid, err)
			continue
		}
		statuses := map[string]int{}
		minD, maxD := "9999", "0000"
		for _, tx := range txs {
			statuses[tx.Status]++
			d := tx.BookingDate
			if d == "" {
				d = tx.TransactionDate
			}
			if d != "" && d < minD {
				minD = d
			}
			if d > maxD {
				maxD = d
			}
		}
		t.Logf("%s: %d transactions in %d page(s), statuses %v, dates %s → %s", uid, len(txs), pages, statuses, minD, maxD)
	}
}
