package web

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

func TestPreviewSummary(t *testing.T) {
	rows := func(n int) []syncer.PreviewRow { return make([]syncer.PreviewRow, n) }
	cases := []struct {
		pv   syncer.Preview
		want string
	}{
		{syncer.Preview{}, "Nothing new to import."},
		{syncer.Preview{Creates: rows(1)}, "1 new transaction."},
		{syncer.Preview{Creates: rows(3), Promotes: 1, Voids: 2, Held: 1},
			"3 new transactions, 1 pending payment now booked, 2 cancelled pending payments to remove, 1 needs your decision (see Issues)."},
	}
	for _, c := range cases {
		if got := previewSummary(&c.pv); got != c.want {
			t.Errorf("%q, want %q", got, c.want)
		}
	}
}

func TestPreviewPageGuidesTheReview(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	amt := "12.30"
	over := []wf.ActivityDetails{{ID: "m1", Date: "2026-11-09", Amount: &amt, ActivityType: "TRANSFER_OUT", Comment: strPtr("Shop A")}}
	rec := func(id string) normalize.Record {
		return normalize.Record{ID: id, Date: "2026-11-10", Direction: "DBIT", Amount: decimal.RequireFromString("12.30"), Currency: "EUR", Status: "BOOK"}
	}
	token := e.server.putPreview(&storedPreview{BankAccountID: 1, Name: "Checking", Currency: "EUR", Created: e.server.Now(), Preview: &syncer.Preview{
		Creates:        []syncer.PreviewRow{{Record: rec("a"), Overlaps: over, Suggested: true}, {Record: rec("b"), Overlaps: over}, {Record: rec("c")}},
		OpeningOffered: true, OpeningBalance: "CLBD 100.00 EUR on 2026-11-17", OpeningAmount: "150", OpeningType: "DEPOSIT"}})
	_, body := e.get(t, "/preview/"+token)
	for _, want := range []string{
		"3 new transactions. Nothing is written until you import.",
		"<strong>2 may already be in Wealthfolio.</strong> 1 is ticked to be left out; check the highlighted rows.",
		`<tr class="overlap">`, `data-only-overlaps`,
		"In Wealthfolio: 2026-11-09 12.30 transfer out",
		">Import <span data-import-count>2</span> of 3<",
		"Create the opening balance: a deposit of 150 EUR the day before the first transaction",
		"From the bank balance (CLBD 100.00 EUR on 2026-11-17). Not created if you leave transactions out.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if n := strings.Count(body, `<tr class="overlap">`); n != 2 {
		t.Errorf("highlighted rows = %d, want 2", n)
	}
}

func strPtr(s string) *string { return &s }
