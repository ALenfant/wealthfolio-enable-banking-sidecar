package syncer

import (
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// importWithOpening previews the first import, then imports that preview
// with the opening balance box ticked.
func importWithOpening(t *testing.T, h *harness, mod func(*Trigger)) AccountReport {
	t.Helper()
	rep, err := h.e.Run(h.ctx, Trigger{Name: "preview", PSU: present.PSU, DryRun: true})
	if err != nil || len(rep.Accounts) != 1 || rep.Accounts[0].Prefetch == nil {
		t.Fatalf("preview %+v %v", rep, err)
	}
	trig := Trigger{Name: "manual", PSU: present.PSU, Only: []int64{1}, Prefetched: rep.Accounts[0].Prefetch, OpeningDeposit: true}
	if mod != nil {
		mod(&trig)
	}
	return h.run(t, trig)
}

// openingSetup: two transactions netting -50 from 2026-11-03, and a booked
// bank balance of 100 on 2026-11-17, so the opening balance is 150.
func openingSetup(t *testing.T) *harness { return openingSetupOn(t, simulated) }

func openingSetupOn(t *testing.T, b wfBackend) *harness {
	t.Helper()
	h := setupOn(t, b, wf.AccountTypeCash, "", "EUR")
	h.e.Tolerance = decimal.RequireFromString("0.01")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-03", "-80", "DBIT", "a"), btx("E2", "2026-11-05", "30", "CRDT", "b")}}
	h.bank.balances = []eb.Balance{
		{BalanceType: "ITAV", BalanceAmount: eb.Amount{Currency: "EUR", Amount: "90"}},
		{BalanceType: "CLBD", BalanceAmount: eb.Amount{Currency: "EUR", Amount: "100.00"}, ReferenceDate: "2026-11-17"},
	}
	return h
}

func openingRows(h *harness) []wf.ActivityDetails {
	var out []wf.ActivityDetails
	for _, a := range h.srv.All() {
		if a.SourceRecordID != nil && strings.HasSuffix(*a.SourceRecordID, ":"+OpeningRecordID) {
			out = append(out, a)
		}
	}
	return out
}

func TestOpeningDepositCreated(t *testing.T) {
	t.Parallel()
	h := openingSetup(t)
	ar := importWithOpening(t, h, nil)
	rows := openingRows(h)
	if len(rows) != 1 {
		t.Fatalf("opening rows = %d (report %+v)", len(rows), ar)
	}
	o := rows[0]
	want := normalize.SourceRecordID(normalize.AccountKey("hash-1", "EUR"), OpeningRecordID)
	if o.ActivityType != wf.TypeDeposit || *o.Amount != "150" || o.Date[:10] != "2026-11-02" ||
		o.Status != wf.StatusPosted || *o.SourceRecordID != want || o.SourceSystem == nil || *o.SourceSystem != "ENABLE_BANKING" {
		t.Fatalf("opening row %+v (amount %s)", o, *o.Amount)
	}
	if ar.Opening == nil || ar.Opening.Amount != "150" || ar.Opening.Type != wf.TypeDeposit || ar.Opening.Date != "2026-11-02" {
		t.Fatalf("report opening %+v", ar.Opening)
	}
	if ar.Reconcile != "ok" {
		t.Fatalf("reconcile %q", ar.Reconcile)
	}
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); m.BalanceGap == nil || !decimal.RequireFromString(*m.BalanceGap).IsZero() {
		t.Fatalf("stored gap %v", m.BalanceGap)
	}
	if ar.Status != StatusOK || len(openIssues(t, h, "balance_gap")) != 0 {
		t.Fatalf("status %s, issues", ar.Status)
	}
}

func TestOpeningWithdrawalWhenOverdrawn(t *testing.T) {
	t.Parallel()
	h := openingSetup(t)
	h.bank.balances[1].BalanceAmount.Amount = "-120.00" // opening = -70
	importWithOpening(t, h, nil)
	rows := openingRows(h)
	if len(rows) != 1 || rows[0].ActivityType != wf.TypeWithdrawal || *rows[0].Amount != "70" {
		t.Fatalf("opening rows %+v", rows)
	}
}

func TestOpeningNotCreated(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, reason string
		prepare      func(t *testing.T, h *harness) func(*Trigger)
	}{
		{"box unticked", "", func(t *testing.T, h *harness) func(*Trigger) {
			return func(tr *Trigger) { tr.OpeningDeposit = false }
		}},
		{"without a preview", "preview", func(t *testing.T, h *harness) func(*Trigger) {
			return func(tr *Trigger) { tr.Prefetched, tr.SkipPreview = nil, true }
		}},
		{"available balance only", "closing booked", func(t *testing.T, h *harness) func(*Trigger) {
			h.bank.balances = h.bank.balances[:1]
			return nil
		}},
		{"intraday balance", "closing booked", func(t *testing.T, h *harness) func(*Trigger) {
			h.bank.balances[1].BalanceType = "ITBD"
			return nil
		}},
		{"no reference date", "reference date", func(t *testing.T, h *harness) func(*Trigger) {
			h.bank.balances[1].ReferenceDate = ""
			return nil
		}},
		{"balance older than the transactions", "older", func(t *testing.T, h *harness) func(*Trigger) {
			h.bank.balances[1].ReferenceDate = "2026-11-01"
			return nil
		}},
		{"balance unreadable at preview", "balance", func(t *testing.T, h *harness) func(*Trigger) {
			h.bank.balances = nil
			return nil
		}},
		{"unreadable row", "not be imported", func(t *testing.T, h *harness) func(*Trigger) {
			h.bank.pages[0] = append(h.bank.pages[0], btx("E3", "2026-11-06", "abc", "DBIT", "c"))
			return nil
		}},
		{"excluded row", "not imported", func(t *testing.T, h *harness) func(*Trigger) {
			return func(tr *Trigger) {
				recs, _ := normalize.Normalize(tr.Prefetched.Txs, normalize.Options{AccountKey: normalize.AccountKey("hash-1", "EUR")})
				tr.Exclude = recs[:1]
			}
		}},
		{"manual history", "other activities", func(t *testing.T, h *harness) func(*Trigger) {
			manual(h, "m1", "2026-10-01", "10")
			return nil
		}},
		{"opening already there", "already", func(t *testing.T, h *harness) func(*Trigger) {
			src := normalize.SourceRecordID(normalize.AccountKey("hash-1", "EUR"), OpeningRecordID)
			sys, amt := "ENABLE_BANKING", "20" // a gap remains
			h.wf.Insert(wf.ActivityDetails{ID: "o1", AccountID: "wf-cash", ActivityType: wf.TypeDeposit, Status: wf.StatusPosted,
				Date: "2026-11-02T00:00:00+00:00", Amount: &amt, Currency: "EUR", UpdatedAt: "x", SourceSystem: &sys, SourceRecordID: &src})
			return nil
		}},
		{"no gap", "", func(t *testing.T, h *harness) func(*Trigger) {
			h.bank.balances[1].BalanceAmount.Amount = "-50.00"
			return nil
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := openingSetup(t)
			mod := c.prepare(t, h)
			before := len(openingRows(h))
			ar := importWithOpening(t, h, mod)
			if n := len(openingRows(h)); n != before {
				t.Fatalf("opening rows %d → %d", before, n)
			}
			if ar.Opening != nil {
				t.Fatalf("report opening %+v", ar.Opening)
			}
			if c.reason == "" && ar.OpeningSkipped != "" || !strings.Contains(ar.OpeningSkipped, c.reason) {
				t.Fatalf("skip reason %q, want %q", ar.OpeningSkipped, c.reason)
			}
		})
	}
}

func TestOpeningNotCreatedOnIncrementalRun(t *testing.T) {
	t.Parallel()
	h := openingSetup(t)
	h.run(t, attended)
	*h.now = h.now.Add(time.Hour)
	ar := h.run(t, Trigger{Name: "manual", PSU: present.PSU, OpeningDeposit: true})
	if len(openingRows(h)) != 0 || !strings.Contains(ar.OpeningSkipped, "first import") {
		t.Fatalf("rows %d, reason %q", len(openingRows(h)), ar.OpeningSkipped)
	}
}

// A transaction booked between the preview and the import is in the fresh
// balance but not in the imported rows: the opening uses the preview's balance.
func TestOpeningUsesThePreviewBalance(t *testing.T) {
	t.Parallel()
	h := openingSetup(t)
	ar := importWithOpening(t, h, func(*Trigger) { h.bank.balances[1].BalanceAmount.Amount = "75.00" })
	rows := openingRows(h)
	if len(rows) != 1 || *rows[0].Amount != "150" {
		t.Fatalf("opening rows %+v", rows)
	}
	if ar.Reconcile != "gap" {
		t.Fatalf("the later booking should show as a gap until imported: %q", ar.Reconcile)
	}
}

func TestUndoKeepsAnEditedOpening(t *testing.T) {
	t.Parallel()
	h := openingSetup(t)
	importWithOpening(t, h, nil)
	o := openingRows(h)[0]
	userEdit(h.wf, o.ID, "my opening")
	if _, err := h.e.Undo(h.ctx, 1, true, false); err != nil {
		t.Fatal(err)
	}
	if len(openingRows(h)) != 1 {
		t.Fatal("undo deleted the edited opening balance")
	}
	if _, err := h.e.Undo(h.ctx, 1, true, true); err != nil {
		t.Fatal(err)
	}
	if len(openingRows(h)) != 0 {
		t.Fatal("undo -include-edited kept the opening balance")
	}
}

func TestOpeningNotCreatedOnDryRun(t *testing.T) {
	t.Parallel()
	h := openingSetup(t)
	rep, err := h.e.Run(h.ctx, Trigger{Name: "preview", PSU: present.PSU, DryRun: true, OpeningDeposit: true})
	if err != nil || len(openingRows(h)) != 0 || rep.Accounts[0].Opening != nil {
		t.Fatalf("dry run created an opening: %v %+v", err, rep)
	}
}

func TestOpeningNotCreatedForCards(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCreditCard, "wf-card", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-03", "-80", "DBIT", "a")}}
	h.bank.balances = []eb.Balance{{BalanceType: "CLBD", BalanceAmount: eb.Amount{Currency: "EUR", Amount: "-200.00"}, ReferenceDate: "2026-11-17"}}
	ar := importWithOpening(t, h, nil)
	if len(openingRows(h)) != 0 || !strings.Contains(ar.OpeningSkipped, "credit card") {
		t.Fatalf("card opening: rows %d, reason %q", len(openingRows(h)), ar.OpeningSkipped)
	}
}

func TestOpeningUndoneAndRecreated(t *testing.T) {
	t.Parallel()
	h := openingSetup(t)
	h.wf.SetSpending(true, "wf-cash")
	importWithOpening(t, h, nil)
	if _, err := h.e.Undo(h.ctx, 1, true, false); err != nil {
		t.Fatal(err)
	}
	if n := len(openingRows(h)); n != 0 {
		t.Fatalf("undo kept %d opening row(s)", n)
	}
	*h.now = h.now.Add(time.Hour)
	importWithOpening(t, h, nil)
	if n := len(openingRows(h)); n != 1 {
		t.Fatalf("re-import: %d opening rows", n)
	}
}

func TestRebuildSkipsOpeningDeposit(t *testing.T) {
	t.Parallel()
	h := openingSetup(t)
	importWithOpening(t, h, nil)
	if len(openingRows(h)) != 1 {
		t.Fatal("no opening row to rebuild around")
	}
	if _, err := h.e.Store.DB.Exec(`DELETE FROM ledger_entries`); err != nil {
		t.Fatal(err)
	}
	res, err := h.e.RebuildLedger(h.ctx, 1)
	if err != nil || res.Found != 2 {
		t.Fatalf("rebuild %+v %v: the opening balance is not a bank transaction", res, err)
	}
	entries, _ := h.e.Store.Q.ListLedgerEntries(h.ctx, 1)
	for _, en := range entries {
		if en.RecordID == OpeningRecordID {
			t.Fatal("rebuild made the opening balance a ledger entry")
		}
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
}

func previewOf(t *testing.T, h *harness) *Preview {
	t.Helper()
	rep, err := h.e.Run(h.ctx, Trigger{Name: "preview", PSU: present.PSU, DryRun: true})
	if err != nil || rep.Accounts[0].Preview == nil {
		t.Fatalf("preview %+v %v", rep, err)
	}
	return rep.Accounts[0].Preview
}

func TestPreviewOffersOpening(t *testing.T) {
	t.Parallel()
	h := openingSetup(t)
	if pv := previewOf(t, h); !pv.OpeningOffered || pv.OpeningReason != "" {
		t.Fatalf("offered %v, reason %q", pv.OpeningOffered, pv.OpeningReason)
	}
}

func TestPreviewDoesNotOfferOpening(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, reason string
		prepare      func(h *harness)
	}{
		{"manual history", "other activities", func(h *harness) { manual(h, "m1", "2026-10-01", "10") }},
		{"intraday balance", "closing booked", func(h *harness) { h.bank.balances[1].BalanceType = "ITBD" }},
		{"no reference date", "reference date", func(h *harness) { h.bank.balances[1].ReferenceDate = "" }},
		{"balance unreadable", "balance", func(h *harness) { h.bank.balances = nil }},
		{"unreadable row", "not be imported", func(h *harness) {
			h.bank.pages[0] = append(h.bank.pages[0], btx("E3", "2026-11-06", "abc", "DBIT", "c"))
		}},
		{"balance older than the transactions", "older", func(h *harness) { h.bank.balances[1].ReferenceDate = "2026-11-01" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := openingSetup(t)
			c.prepare(h)
			pv := previewOf(t, h)
			if pv.OpeningOffered || !strings.Contains(pv.OpeningReason, c.reason) {
				t.Fatalf("offered %v, reason %q, want %q", pv.OpeningOffered, pv.OpeningReason, c.reason)
			}
		})
	}
}

func TestPreviewDoesNotOfferOpeningForCards(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCreditCard, "wf-card", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-03", "-80", "DBIT", "a")}}
	if pv := previewOf(t, h); pv.OpeningOffered || !strings.Contains(pv.OpeningReason, "credit card") {
		t.Fatalf("offered %v, reason %q", pv.OpeningOffered, pv.OpeningReason)
	}
}

// expectedBalanceOnly: the bank gives an expected balance (XPCD), no booked one.
func expectedBalanceOnly(h *harness) {
	h.bank.balances = []eb.Balance{
		{BalanceType: "ITAV", BalanceAmount: eb.Amount{Currency: "EUR", Amount: "90"}},
		{BalanceType: "XPCD", BalanceAmount: eb.Amount{Currency: "EUR", Amount: "100.00"}, ReferenceDate: "2026-11-17"},
	}
}

func TestPreviewShowsTheOpeningAmount(t *testing.T) {
	t.Parallel()
	h := openingSetup(t)
	pv := previewOf(t, h)
	if !pv.OpeningOffered || pv.OpeningApprox || pv.OpeningAmount != "150" || pv.OpeningType != wf.TypeDeposit ||
		pv.OpeningBalance != "CLBD 100.00 EUR on 2026-11-17" {
		t.Fatalf("preview opening %+v", pv)
	}
}

func TestPreviewOffersOpeningFromExpectedBalance(t *testing.T) {
	t.Parallel()
	h := openingSetup(t)
	expectedBalanceOnly(h)
	pv := previewOf(t, h)
	if !pv.OpeningOffered || !pv.OpeningApprox || pv.OpeningAmount != "150" || pv.OpeningBalance != "XPCD 100.00 EUR on 2026-11-17" {
		t.Fatalf("preview opening %+v", pv)
	}
}

func TestOpeningFromExpectedBalance(t *testing.T) {
	t.Parallel()
	h := openingSetup(t)
	expectedBalanceOnly(h)
	ar := importWithOpening(t, h, nil)
	rows := openingRows(h)
	if len(rows) != 1 || *rows[0].Amount != "150" || rows[0].Comment == nil || !strings.Contains(*rows[0].Comment, "expected balance") {
		t.Fatalf("opening rows %+v (report %+v)", rows, ar)
	}
}

func TestOpeningPrefersTheBookedBalance(t *testing.T) {
	t.Parallel()
	h := openingSetup(t)
	h.bank.balances = append(h.bank.balances, eb.Balance{BalanceType: "XPCD",
		BalanceAmount: eb.Amount{Currency: "EUR", Amount: "999"}, ReferenceDate: "2026-11-17"})
	importWithOpening(t, h, nil)
	if rows := openingRows(h); len(rows) != 1 || *rows[0].Amount != "150" {
		t.Fatalf("opening rows %+v", rows)
	}
}

// An expected balance counts the pending payments the bank lists; the opening
// leaves them out, since Wealthfolio's balance counts only posted rows.
func TestOpeningFromExpectedBalanceLeavesOutListedPending(t *testing.T) {
	t.Parallel()
	h := openingSetup(t)
	expectedBalanceOnly(h)
	h.bank.balances[1].BalanceAmount.Amount = "80.00" // booked 100, pending -20
	h.bank.pages[0] = append(h.bank.pages[0], ptx("P1", "2026-11-16", "20", "c"))
	if pv := previewOf(t, h); pv.OpeningAmount != "150" {
		t.Fatalf("preview amount %q", pv.OpeningAmount)
	}
	importWithOpening(t, h, nil)
	if rows := openingRows(h); len(rows) != 1 || *rows[0].Amount != "150" {
		t.Fatalf("opening rows %+v", rows)
	}
}
