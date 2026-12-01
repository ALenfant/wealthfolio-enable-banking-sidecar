package syncer

import (
	"fmt"
	"testing"
	"time"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

// openIssues returns the open issues of a kind.
func openIssues(t *testing.T, h *harness, kind string) []db.Issue {
	t.Helper()
	all, err := h.e.Store.Q.ListOpenIssues(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var out []db.Issue
	for _, i := range all {
		if i.Kind == kind {
			out = append(out, i)
		}
	}
	return out
}

func tenRows() []eb.Transaction {
	var txs []eb.Transaction
	for i := range 10 {
		txs = append(txs, btx(fmt.Sprintf("E%d", i), fmt.Sprintf("2026-11-%02d", i+1), "-1", "DBIT", fmt.Sprintf("row%d", i)))
	}
	return txs
}

func TestArchivedTargetSkipsWithoutMarkingDeleted(t *testing.T) {
	t.Parallel()
	h := pendingHarness(t)
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x"), ptx("P1", "2026-11-15", "-9", "Shop")}}
	h.run(t, attended)

	h.wf.HideAccount("wf-cash", true)
	for range 2 {
		*h.now = h.now.Add(12 * time.Hour)
		ar := h.run(t, scheduled)
		if ar.Status != StatusSkipped || ar.Reason != "mapping_invalid" || ar.DeletedInWF != 0 || ar.Pages != 0 {
			t.Fatalf("archived target: %+v", ar)
		}
	}
	if n := len(openIssues(t, h, "mapping_invalid")); n != 1 {
		t.Fatalf("mapping_invalid issues = %d, want 1 (deduplicated)", n)
	}

	// Un-archived: the bank books the pending row, which is promoted in place.
	h.wf.HideAccount("wf-cash", false)
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x"), btxCP("P1", "2026-11-16", "-9", "Shop")}}
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, scheduled)
	if ar.Status != StatusOK || ar.Promoted != 1 || ar.Created != 0 || h.wf.Creates != 2 {
		t.Fatalf("after un-archiving: %+v creates=%d", ar, h.wf.Creates)
	}
}

func TestMassVanishStopsSync(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{tenRows()}
	h.run(t, attended)
	for i := range 6 {
		h.wf.DeleteByComment(fmt.Sprintf("row%d", i))
	}
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, scheduled)
	if ar.Status != StatusSkipped || ar.Reason != "vanish_guard" || ar.DeletedInWF != 0 || ar.Created != 0 {
		t.Fatalf("mass vanish: %+v", ar)
	}
	if n := len(openIssues(t, h, "vanish_guard")); n != 1 {
		t.Fatalf("vanish_guard issues = %d", n)
	}
}

func TestEmptySearchStopsSync(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "only")}}
	h.run(t, attended)
	h.wf.DeleteByComment("only") // a single tracked row, and search returns nothing
	*h.now = h.now.Add(12 * time.Hour)
	if ar := h.run(t, scheduled); ar.Reason != "vanish_guard" || ar.DeletedInWF != 0 {
		t.Fatalf("empty search: %+v", ar)
	}
}

func TestFewDeletionsStillHonoured(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{tenRows()}
	h.run(t, attended)
	h.wf.DeleteByComment("row1")
	h.wf.DeleteByComment("row2")
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, scheduled)
	if ar.Status != StatusOK || ar.DeletedInWF != 2 || ar.Created != 0 {
		t.Fatalf("few deletions: %+v", ar)
	}
}

func TestVanishOverrideConfirmsDeletions(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{tenRows()}
	h.run(t, attended)
	for i := range 6 {
		h.wf.DeleteByComment(fmt.Sprintf("row%d", i))
	}
	*h.now = h.now.Add(12 * time.Hour)
	h.run(t, scheduled)
	iss := openIssues(t, h, "vanish_guard")
	if len(iss) != 1 {
		t.Fatalf("issues %+v", iss)
	}
	if err := h.e.ConfirmIssue(h.ctx, iss[0].ID); err != nil {
		t.Fatal(err)
	}
	*h.now = h.now.Add(time.Hour)
	ar := h.run(t, scheduled)
	if ar.Status != StatusOK || ar.DeletedInWF != 6 || ar.Created != 0 {
		t.Fatalf("after confirmation: %+v", ar)
	}
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); m.OverrideVanish != 0 {
		t.Fatal("override not cleared")
	}
	if len(openIssues(t, h, "vanish_guard")) != 0 {
		t.Fatal("issue not acknowledged")
	}
}

func TestRebuildRestoresWronglyDeletedEntries(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x"), btx("E2", "2026-11-11", "-3", "DBIT", "y")}}
	h.run(t, attended)
	if _, err := h.e.Store.DB.Exec(`UPDATE ledger_entries SET state = 'deleted_in_wf'`); err != nil {
		t.Fatal(err)
	}
	res, err := h.e.RebuildLedger(h.ctx, 1)
	if err != nil || res.Restored != 2 {
		t.Fatalf("rebuild %+v %v", res, err)
	}
	entries, _ := h.e.Store.Q.ListLedgerEntries(h.ctx, 1)
	for _, en := range entries {
		if en.State != StateWritten || en.WfActivityID == nil {
			t.Fatalf("entry not restored: %+v", en)
		}
	}
}

func TestEngineSkipsMovedMapping(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x")}}
	h.run(t, attended)
	if a, _ := h.e.Store.Q.GetBankAccount(h.ctx, 1); a.LedgerWfAccountID == nil || *a.LedgerWfAccountID != "wf-cash" {
		t.Fatalf("ledger account not recorded: %v", a.LedgerWfAccountID)
	}
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET wf_account_id = 'wf-cash2'`); err != nil {
		t.Fatal(err)
	}
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, scheduled)
	if ar.Status != StatusSkipped || ar.Reason != "mapping_moved" || ar.DeletedInWF != 0 {
		t.Fatalf("moved mapping: %+v", ar)
	}
}

func TestForgetAccountClearsLedger(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x")}}
	h.run(t, attended)
	if err := h.e.ForgetAccount(h.ctx, 1); err != nil {
		t.Fatal(err)
	}
	q := h.e.Store.Q
	if n, _ := q.CountLedgerEntries(h.ctx, 1); n != 0 {
		t.Fatalf("entries left: %d", n)
	}
	if a, _ := q.GetBankAccount(h.ctx, 1); a.LedgerWfAccountID != nil {
		t.Fatal("ledger account kept")
	}
}
