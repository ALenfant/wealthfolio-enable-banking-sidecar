package syncer

import (
	"testing"
	"time"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// keptSetup imports pending P1 (2026-11-12), the user edits it, and the bank
// stops listing it. Default vanish_after_days (10), daily runs.
func keptSetup(t *testing.T) *harness {
	t.Helper()
	h := pendingHarness(t)
	h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-12", "-9", "Shop")}}
	h.run(t, attended)
	userEdit(h.wf, "act1", "my note")
	h.bank.pages = [][]eb.Transaction{{}}
	return h
}

func TestKeptPendingStopsStretchingWindow(t *testing.T) {
	t.Parallel()
	h := keptSetup(t)
	edited := 0
	var last AccountReport
	for range 40 {
		*h.now = h.now.Add(24 * time.Hour)
		ar := h.run(t, scheduled)
		edited += ar.UserEdited
		if !ar.DeepRead {
			last = ar
		}
	}
	if edited != 1 {
		t.Fatalf("void attempts on the kept row = %d, want 1", edited)
	}
	if last.Window[0] == "2026-11-12" {
		t.Fatalf("the kept row still stretches the window: %v", last.Window)
	}
	if h.wf.Get("act1").Status != wf.StatusPending {
		t.Fatal("an edited row was voided")
	}
}

func TestPendingKeptIssueWithDefaultVanishDays(t *testing.T) {
	t.Parallel()
	h := keptSetup(t)
	for range 30 {
		*h.now = h.now.Add(24 * time.Hour)
		h.run(t, scheduled)
	}
	if n := len(openIssues(t, h, "pending_kept")); n != 1 {
		t.Fatalf("pending_kept issues = %d, want 1", n)
	}
}

func TestKeptPendingRevivedWhenBankListsItAgain(t *testing.T) {
	t.Parallel()
	h := keptSetup(t)
	for range 15 {
		*h.now = h.now.Add(24 * time.Hour)
		h.run(t, scheduled)
	}
	en, _ := h.e.Store.Q.GetLedgerEntry(h.ctx, 1)
	if en.KeptAt == nil {
		t.Fatal("not kept")
	}
	h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-12", "-9", "Shop")}}
	*h.now = h.now.Add(24 * time.Hour)
	// The kept row no longer widens the window: the weekly deep read reaches it.
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET deep_read_at = NULL, deep_read_attempt_at = NULL`); err != nil {
		t.Fatal(err)
	}
	if ar := h.run(t, attended); !ar.DeepRead {
		t.Fatalf("expected a deep read: %+v", ar)
	}
	if en, _ := h.e.Store.Q.GetLedgerEntry(h.ctx, 1); en.KeptAt != nil {
		t.Fatal("kept_at not cleared when the bank lists the row again")
	}
}

// staleSetup leaves an open pending row behind the 90-day horizon.
func staleSetup(t *testing.T) (*harness, int64) {
	t.Helper()
	h := pendingHarness(t)
	h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-12", "-9", "Shop")}}
	h.run(t, attended)
	h.bank.pages = [][]eb.Transaction{{}}
	*h.now = h.now.Add(100 * 24 * time.Hour)
	h.run(t, scheduled)
	h.run(t, scheduled) // deduplicated
	iss := openIssues(t, h, "pending_stale")
	if len(iss) != 1 || iss[0].LedgerEntryID == nil {
		t.Fatalf("pending_stale issues %+v", iss)
	}
	return h, *iss[0].LedgerEntryID
}

func TestStalePendingVoidedOnRequest(t *testing.T) {
	t.Parallel()
	h, id := staleSetup(t)
	if err := h.e.Resolve(h.ctx, id, ResolveVoidPending, 0); err != nil {
		t.Fatal(err)
	}
	if h.wf.Get("act1").Status != wf.StatusVoid {
		t.Fatal("not voided")
	}
	if en, _ := h.e.Store.Q.GetLedgerEntry(h.ctx, id); en.State != StateVoided {
		t.Fatalf("entry %+v", en)
	}
}

func TestStalePendingKeptOnRequest(t *testing.T) {
	t.Parallel()
	h, id := staleSetup(t)
	if err := h.e.Resolve(h.ctx, id, ResolveKeepPending, 0); err != nil {
		t.Fatal(err)
	}
	*h.now = h.now.Add(24 * time.Hour)
	h.run(t, scheduled)
	if n := len(openIssues(t, h, "pending_stale")); n != 0 {
		t.Fatalf("issue raised again: %d", n)
	}
	if h.wf.Get("act1").Status != wf.StatusPending {
		t.Fatal("kept row changed")
	}
}

// keptRow leaves P1 (-9 Shop, 2026-11-12) kept after the user edited it.
func keptRow(t *testing.T) *harness {
	t.Helper()
	h := keptSetup(t)
	for range 15 {
		*h.now = h.now.Add(24 * time.Hour)
		h.run(t, scheduled)
	}
	if en, _ := h.e.Store.Q.GetLedgerEntry(h.ctx, 1); en.KeptAt == nil {
		t.Fatal("not kept")
	}
	return h
}

func TestKeptPendingNotPairedWithOtherPayment(t *testing.T) {
	t.Parallel()
	h := keptRow(t)
	// A different booked payment of the same amount, within the match window.
	h.bank.pages = [][]eb.Transaction{{btxCP("B9", "2026-11-14", "-9", "Shop")}}
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET deep_read_at = NULL, deep_read_attempt_at = NULL`); err != nil {
		t.Fatal(err)
	}
	*h.now = h.now.Add(24 * time.Hour)
	ar := h.run(t, attended)
	if ar.Promoted != 0 || ar.Created != 1 || h.wf.Get("act1").Status != wf.StatusPending {
		t.Fatalf("the kept row was reused: %+v status=%s", ar, h.wf.Get("act1").Status)
	}
}

func TestKeptIssueClosedWhenBankListsRowAgain(t *testing.T) {
	t.Parallel()
	h := keptRow(t)
	if len(openIssues(t, h, "pending_kept")) != 1 {
		t.Fatal("no pending_kept issue")
	}
	h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-12", "-9", "Shop")}}
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET deep_read_at = NULL, deep_read_attempt_at = NULL`); err != nil {
		t.Fatal(err)
	}
	*h.now = h.now.Add(24 * time.Hour)
	h.run(t, attended)
	if n := len(openIssues(t, h, "pending_kept")); n != 0 {
		t.Fatalf("obsolete pending_kept issue still open: %d", n)
	}
	// And the void action no longer applies to a row the bank lists.
	if err := h.e.Resolve(h.ctx, 1, ResolveVoidPending, 0); err == nil {
		t.Fatal("voided a pending row the bank still lists")
	}
}
