package syncer

import (
	"testing"
	"time"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
)

func undoSetup(t *testing.T) *harness {
	t.Helper()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.wf.SetSpending(true, "wf-cash") // so undo can see what the user set outside the rows
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "a"), btx("E2", "2026-11-11", "-3", "DBIT", "b"),
		btx("E3", "2026-11-12", "-4", "DBIT", "c")}}
	h.run(t, attended)
	// A manual activity in the same account must never be touched.
	amt := "99"
	h.wf.Insert(wf.ActivityDetails{ID: "manual", AccountID: "wf-cash", ActivityType: wf.TypeDeposit,
		Status: wf.StatusPosted, Date: "2026-11-01T00:00:00+00:00", Amount: &amt, Currency: "EUR", UpdatedAt: "m"})
	userEdit(h.wf, "act2", "my note") // E2 edited by the user
	return h
}

func TestUndoDryRunChangesNothing(t *testing.T) {
	t.Parallel()
	h := undoSetup(t)
	res, err := h.e.Undo(h.ctx, 1, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Delete != 2 || res.KeptEdited != 1 || res.Deleted != 0 || h.wf.Deletes != 0 {
		t.Fatalf("dry run %+v deletes=%d", res, h.wf.Deletes)
	}
	if res.From != "2026-11-10" || res.To != "2026-11-12" {
		t.Fatalf("range %+v", res)
	}
}

func TestUndoRollsBackAccount(t *testing.T) {
	t.Parallel()
	h := undoSetup(t)
	res, err := h.e.Undo(h.ctx, 1, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 2 || h.wf.Deletes != 2 {
		t.Fatalf("undo %+v", res)
	}
	if !h.wf.Has("manual") {
		t.Fatal("manual activity deleted")
	}
	if !h.wf.Has("act2") {
		t.Fatal("edited activity deleted without -include-edited")
	}
	m, _ := h.e.Store.Q.GetMapping(h.ctx, 1)
	if m.BackfillDoneAt != nil || m.CheckpointDate != nil {
		t.Fatalf("progress not reset: %+v", m)
	}
	// The next import asks for a preview again, then re-creates only what was undone.
	*h.now = h.now.Add(time.Hour)
	if ar := h.run(t, present); ar.Reason != "preview_required" {
		t.Fatalf("after undo: %+v", ar)
	}
	ar := h.run(t, attended)
	if ar.Created != 2 || ar.Unchanged != 1 {
		t.Fatalf("re-import: %+v", ar)
	}
}

func TestUndoIncludeEdited(t *testing.T) {
	t.Parallel()
	h := undoSetup(t)
	res, err := h.e.Undo(h.ctx, 1, true, true)
	if err != nil || res.Deleted != 3 {
		t.Fatalf("undo %+v %v", res, err)
	}
	if n, _ := h.e.Store.Q.CountLedgerEntries(h.ctx, 1); n != 0 {
		t.Fatalf("ledger entries left: %d", n)
	}
}

// linkAsTransfer simulates the user retyping an imported withdrawal and linking
// it to a transfer in another account (Wealthfolio deletes linked rows together).
func linkAsTransfer(h *harness, id string, retype bool) {
	h.wf.Modify(id, func(a *wffake.Activity) {
		g := "group-1"
		a.SourceGroupID = &g
		if retype {
			a.Type = "TRANSFER_OUT"
		}
	})
}

func TestUndoSkipsLinkedTransfers(t *testing.T) {
	t.Parallel()
	h := undoSetup(t)
	linkAsTransfer(h, "act3", false)
	res, err := h.e.Undo(h.ctx, 1, true, true) // even with -include-edited
	if err != nil {
		t.Fatal(err)
	}
	if res.KeptLinked != 1 || res.Deleted != 2 {
		t.Fatalf("undo %+v", res)
	}
	if !h.wf.Has("act3") {
		t.Fatal("linked transfer deleted")
	}
}

func TestUndoAfterRebuildSkipsRetypedRows(t *testing.T) {
	t.Parallel()
	h := undoSetup(t)
	linkAsTransfer(h, "act3", true)
	if _, err := h.e.Store.DB.Exec(`DELETE FROM ledger_entries`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.RebuildLedger(h.ctx, 1); err != nil {
		t.Fatal(err)
	}
	res, err := h.e.Undo(h.ctx, 1, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !h.wf.Has("act3") || res.KeptLinked != 1 {
		t.Fatalf("retyped row deleted after a rebuild: %+v", res)
	}
}

// An account outside Spending cannot have categories, splits or event tags,
// so undo deletes its untouched activities without -include-edited, and
// still keeps the ones the user edited.
func TestUndoOutsideSpending(t *testing.T) {
	t.Parallel()
	h := undoSetup(t)
	h.wf.SetSpending(false)
	res, err := h.e.Undo(h.ctx, 1, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 2 || res.KeptEdited != 1 || res.KeptUnknown != 0 || !h.wf.Has("act2") {
		t.Fatalf("undo %+v", res)
	}
}
