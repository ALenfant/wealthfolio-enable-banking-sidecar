package syncer

import (
	"fmt"
	"testing"
	"time"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

// heldLookalike runs a sync where the bank renamed E1 to F1 and reworded it,
// and returns the held ledger entry and its issue.
func heldLookalike(t *testing.T) (*harness, db.LedgerEntry, db.Issue) {
	t.Helper()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "-10", "DBIT", "coffee")}}
	h.run(t, attended)
	h.bank.pages = [][]eb.Transaction{{btx("F1", "2026-11-10", "-10", "DBIT", "coffee shop")}}
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, scheduled)
	if ar.Created != 0 || ar.Conflicts != 1 || h.wf.Creates != 1 {
		t.Fatalf("renamed reference: %+v creates=%d", ar, h.wf.Creates)
	}
	iss := openIssues(t, h, IssueLookalike)
	if len(iss) != 1 || iss[0].LedgerEntryID == nil {
		t.Fatalf("lookalike issues %+v", iss)
	}
	en, err := h.e.Store.Q.GetLedgerEntry(h.ctx, *iss[0].LedgerEntryID)
	if err != nil || en.State != StateConflict || en.RecordID != "r:F1:2026-11-10" {
		t.Fatalf("held entry %+v %v", en, err)
	}
	return h, en, iss[0]
}

func TestChangedReferencesAreHeldNotDuplicated(t *testing.T) {
	t.Parallel()
	heldLookalike(t)
}

// A renamed reference whose row is otherwise identical (same day, amount,
// direction and description) is the same transaction: it is linked to the
// imported activity without asking, and nothing is written to Wealthfolio.
func TestRenamedReferenceSameTextIsLinked(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "-10", "DBIT", "coffee")}}
	h.run(t, attended)
	h.bank.pages = [][]eb.Transaction{{btx("F1", "2026-11-10", "-10", "DBIT", "coffee")}}
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, scheduled)
	if ar.Created != 0 || ar.Conflicts != 0 || ar.Rekeyed != 1 || h.wf.Creates != 1 || h.wf.Updates != 0 {
		t.Fatalf("renamed reference: %+v creates=%d updates=%d", ar, h.wf.Creates, h.wf.Updates)
	}
	*h.now = h.now.Add(12 * time.Hour)
	if ar := h.run(t, scheduled); ar.Rekeyed != 0 || ar.Unchanged != 1 {
		t.Fatalf("next run: %+v", ar)
	}
}

func TestLookalikeResolveSame(t *testing.T) {
	t.Parallel()
	h, en, iss := heldLookalike(t)
	target := lookalikeTarget(t, iss)
	if err := h.e.Resolve(h.ctx, en.ID, ResolveSame, target); err != nil {
		t.Fatal(err)
	}
	if h.wf.Creates != 1 || h.wf.Updates != 0 {
		t.Fatalf("Same wrote to Wealthfolio: creates=%d updates=%d", h.wf.Creates, h.wf.Updates)
	}
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, scheduled)
	if ar.Created != 0 || ar.Conflicts != 0 || ar.Unchanged != 1 {
		t.Fatalf("after Same: %+v", ar)
	}
}

func TestLookalikeResolveNew(t *testing.T) {
	t.Parallel()
	h, en, _ := heldLookalike(t)
	if err := h.e.Resolve(h.ctx, en.ID, ResolveCreate, 0); err != nil {
		t.Fatal(err)
	}
	if h.wf.Creates != 2 {
		t.Fatalf("New did not create: %d", h.wf.Creates)
	}
}

func TestLookalikeSameRejectsWrongTarget(t *testing.T) {
	t.Parallel()
	h, en, _ := heldLookalike(t)
	if err := h.e.Resolve(h.ctx, en.ID, ResolveSame, en.ID); err == nil {
		t.Fatal("matching a record with itself must fail")
	}
}

func lookalikeTarget(t *testing.T, iss db.Issue) int64 {
	t.Helper()
	var id int64
	if iss.DetailJson == nil {
		t.Fatal("no detail")
	}
	if _, err := fmt.Sscanf(detailValue(*iss.DetailJson, "target"), "%d", &id); err != nil {
		t.Fatalf("target in %s: %v", *iss.DetailJson, err)
	}
	return id
}

// tenRecent returns 10 booked rows dated 2026-11-08 … 2026-11-17.
func tenRecent(prefix, amount string) []eb.Transaction {
	var txs []eb.Transaction
	for i := range 10 {
		txs = append(txs, btx(fmt.Sprintf("%s%d", prefix, i), fmt.Sprintf("2026-11-%02d", 8+i), amount, "DBIT", fmt.Sprintf("row%d", i)))
	}
	return txs
}

// breakerSetup imports 10 rows, then the bank returns 6 of them with new
// references and a different amount (so the per-row lookalike rule cannot
// recognise them) next to the 4 unchanged ones.
func breakerSetup(t *testing.T) *harness {
	t.Helper()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{tenRecent("E", "-1")}
	h.run(t, attended)
	changed := tenRecent("G", "-2")[:6]
	h.bank.pages = [][]eb.Transaction{append(changed, tenRecent("E", "-1")[6:]...)}
	*h.now = h.now.Add(12 * time.Hour)
	return h
}

func TestBreakerTripsOnMassNewRowsInReadPeriod(t *testing.T) {
	t.Parallel()
	h := breakerSetup(t)
	before, _ := h.e.Store.Q.GetMapping(h.ctx, 1)
	ar := h.run(t, scheduled)
	if ar.Status != StatusSkipped || ar.Reason != "breaker" || ar.Created != 0 || h.wf.Creates != 10 {
		t.Fatalf("breaker: %+v creates=%d", ar, h.wf.Creates)
	}
	after, _ := h.e.Store.Q.GetMapping(h.ctx, 1)
	if deref(after.CheckpointDate) != deref(before.CheckpointDate) {
		t.Fatalf("checkpoint moved: %v → %v", deref(before.CheckpointDate), deref(after.CheckpointDate))
	}
	if n := len(openIssues(t, h, IssueBreaker)); n != 1 {
		t.Fatalf("breaker issues = %d", n)
	}
}

func TestBreakerOverrideImportsOnce(t *testing.T) {
	t.Parallel()
	h := breakerSetup(t)
	h.run(t, scheduled)
	iss := openIssues(t, h, IssueBreaker)
	if len(iss) != 1 {
		t.Fatalf("issues %+v", iss)
	}
	if err := h.e.ConfirmIssue(h.ctx, iss[0].ID); err != nil {
		t.Fatal(err)
	}
	*h.now = h.now.Add(time.Hour)
	ar := h.run(t, attended)
	if ar.Created != 6 || ar.Reason == "breaker" {
		t.Fatalf("override: %+v", ar)
	}
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); m.OverrideBreaker != 0 {
		t.Fatal("override not cleared")
	}
}

func TestBreakerIgnoresNewRowsAfterOutage(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E0", "2026-11-01", "-1", "DBIT", "old")}}
	h.run(t, attended)
	*h.now = h.now.Add(6 * 24 * time.Hour) // 2026-11-23: six days without a sync
	var fresh []eb.Transaction
	for i := range 8 {
		fresh = append(fresh, btx(fmt.Sprintf("N%d", i), fmt.Sprintf("2026-11-%02d", 18+i%6), "-3", "DBIT", fmt.Sprintf("new%d", i)))
	}
	h.bank.pages = [][]eb.Transaction{fresh}
	ar := h.run(t, scheduled)
	if ar.Status != StatusOK || ar.Created != 8 {
		t.Fatalf("after outage: %+v", ar)
	}
}

func TestBreakerExemptOnBackfill(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	// Coverage left from an earlier import (e.g. before an undo).
	if _, err := h.e.Store.DB.Exec(`INSERT INTO runs (trigger, started_at) VALUES ('x', 't');
		INSERT INTO fetch_coverage (bank_account_id, run_id, date_from, date_to, complete, pages, attended)
		VALUES (1, 1, '2026-10-01', '2026-11-17', 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	h.bank.pages = [][]eb.Transaction{tenRecent("E", "-1")}
	if ar := h.run(t, attended); ar.Created != 10 {
		t.Fatalf("backfill: %+v", ar)
	}
}

func TestReorderedSameReferenceRowsNoConflict(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("CARD", "2026-11-10", "-4", "DBIT", "bakery"), btx("CARD", "2026-11-10", "-60", "DBIT", "fuel")}}
	h.run(t, attended)
	h.bank.pages = [][]eb.Transaction{{btx("CARD", "2026-11-10", "-60", "DBIT", "fuel"), btx("CARD", "2026-11-10", "-4", "DBIT", "bakery")}}
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, scheduled)
	if ar.Status != StatusOK || ar.Conflicts != 0 || ar.Created != 0 || ar.Unchanged != 2 {
		t.Fatalf("reordered: %+v", ar)
	}
}

func TestIdenticalRowsStraddlingWindowNoConflict(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	mk := func(booking string) eb.Transaction {
		return eb.Transaction{TransactionAmount: eb.Amount{Currency: "EUR", Amount: "5"}, CreditDebitIndicator: "DBIT",
			Status: "BOOK", TransactionDate: "2026-11-05", BookingDate: booking, RemittanceInformation: []string{"parking"}}
	}
	h.bank.pages = [][]eb.Transaction{{mk("2026-11-06"), mk("2026-11-08")}}
	h.run(t, attended)
	// The next window starts on 2026-11-07: only the second row is returned,
	// and it is now the first occurrence of its derived id.
	h.bank.pages = [][]eb.Transaction{{mk("2026-11-08")}}
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, scheduled)
	if ar.Window[0] != "2026-11-07" || ar.Status != StatusOK || ar.Conflicts != 0 || ar.Created != 0 {
		t.Fatalf("straddling: %+v", ar)
	}
}

func TestGenuineChangeOfSiblingStillConflicts(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("CARD", "2026-11-10", "-4", "DBIT", "bakery"), btx("CARD", "2026-11-10", "-60", "DBIT", "fuel")}}
	h.run(t, attended)
	h.bank.pages = [][]eb.Transaction{{btx("CARD", "2026-11-10", "-4", "DBIT", "bakery"), btx("CARD", "2026-11-10", "-61", "DBIT", "fuel")}}
	*h.now = h.now.Add(12 * time.Hour)
	if ar := h.run(t, scheduled); ar.Conflicts != 1 || ar.Created != 0 {
		t.Fatalf("changed amount: %+v", ar)
	}
}

// The bank drops one of two same-reference same-day rows and adds a new one:
// the survivor's suffix shifts onto the dropped row's id and the new row takes
// the survivor's old id. The new row must be imported, not lost or merged.
func TestSiblingShiftWithNewRowImportsIt(t *testing.T) {
	t.Parallel()
	for name, newAmount := range map[string]string{"new row sorts last": "-70", "new row sorts first": "-1"} {
		t.Run(name, func(t *testing.T) {
			h := setup(t, "CASH", "wf-cash", "EUR")
			h.bank.pages = [][]eb.Transaction{{btx("CARD", "2026-11-10", "-4", "DBIT", "bakery"), btx("CARD", "2026-11-10", "-60", "DBIT", "fuel")}}
			h.run(t, attended)
			h.bank.pages = [][]eb.Transaction{{btx("CARD", "2026-11-10", "-60", "DBIT", "fuel"), btx("CARD", "2026-11-10", newAmount, "DBIT", "kiosk")}}
			for i := range 2 {
				*h.now = h.now.Add(12 * time.Hour)
				ar := h.run(t, scheduled)
				wantCreated, wantUnchanged := 1, 1
				if i == 1 {
					wantCreated, wantUnchanged = 0, 2
				}
				if ar.Status != StatusOK || ar.Conflicts != 0 || ar.Created != wantCreated || ar.Unchanged != wantUnchanged {
					t.Fatalf("run %d: %+v", i+1, ar)
				}
			}
			if h.wf.Creates != 3 {
				t.Fatalf("Wealthfolio creates = %d, want 3 (the new row is its own activity)", h.wf.Creates)
			}
		})
	}
}

func TestLookalikeSameRejectsDeletedTarget(t *testing.T) {
	t.Parallel()
	h, en, iss := heldLookalike(t)
	h.wf.DeleteByComment("coffee") // the imported activity is gone meanwhile
	if err := h.e.Resolve(h.ctx, en.ID, ResolveSame, lookalikeTarget(t, iss)); err == nil {
		t.Fatal("linked to an activity that no longer exists")
	}
}

// A row without a bank reference whose counterparty text changes gets a new
// derived id; it must be held, not imported twice.
func TestLookalikeHoldsDespiteCounterpartyChange(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	mk := func(cp string) eb.Transaction {
		return eb.Transaction{TransactionAmount: eb.Amount{Currency: "EUR", Amount: "12.5"}, CreditDebitIndicator: "DBIT",
			Status: "BOOK", BookingDate: "2026-11-10", Creditor: &eb.Party{Name: cp}}
	}
	h.bank.pages = [][]eb.Transaction{{mk("CB 1234 SHOP")}}
	h.run(t, attended)
	h.bank.pages = [][]eb.Transaction{{mk("Online Shop SARL")}}
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, scheduled)
	if ar.Created != 0 || ar.Conflicts != 1 || len(openIssues(t, h, IssueLookalike)) != 1 {
		t.Fatalf("counterparty change: %+v", ar)
	}
}

// The notes fallback (bank description or note) must not rewrite rows that
// are already imported, nor create them again (DESIGN.md §7.2).
func TestNotesFallbackLeavesImportedRowsAlone(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	bare := []eb.Transaction{
		{EntryReference: "E1", TransactionAmount: eb.Amount{Currency: "EUR", Amount: "5"}, CreditDebitIndicator: "DBIT",
			Status: "BOOK", BookingDate: "2026-11-10"},
		{TransactionAmount: eb.Amount{Currency: "EUR", Amount: "7"}, CreditDebitIndicator: "DBIT",
			Status: "BOOK", BookingDate: "2026-11-11"}, // derived ID
	}
	h.bank.pages = [][]eb.Transaction{bare}
	h.run(t, attended)
	creates, updates := h.wf.Creates, h.wf.Updates

	described := make([]eb.Transaction, len(bare))
	copy(described, bare)
	for i := range described {
		described[i].Note = "Card payment"
		described[i].BankTransactionCode = &eb.BankTransactionCode{Description: "Card purchase"}
	}
	h.bank.pages = [][]eb.Transaction{described}
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, attended)
	if ar.Status != StatusOK || ar.Created != 0 || ar.Conflicts != 0 || h.wf.Creates != creates || h.wf.Updates != updates {
		t.Fatalf("%+v creates %d→%d updates %d→%d", ar, creates, h.wf.Creates, updates, h.wf.Updates)
	}
}

// Content pairing only handles rows the ledger does not already know by id:
// a bank with stable references gets no aliases and no Wealthfolio writes
// from syncs that bring nothing new.
func TestStableReferencesNoAliasesNoWrites(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	txs := []eb.Transaction{btx("E1", "2026-11-10", "-3", "DBIT", "coffee"), btx("E2", "2026-11-10", "-3", "DBIT", "coffee"),
		btx("E3", "2026-11-11", "9.72", "CRDT", "refund A"), btx("E4", "2026-11-11", "9.72", "CRDT", "refund B")}
	h.bank.pages = [][]eb.Transaction{txs}
	h.run(t, attended)
	creates, updates := h.wf.Creates, h.wf.Updates
	for range 3 {
		*h.now = h.now.Add(24 * time.Hour)
		h.bank.pages = [][]eb.Transaction{txs}
		if ar := h.run(t, scheduled); ar.Created != 0 || ar.Conflicts != 0 || ar.Rekeyed != 0 || ar.Unchanged != 4 {
			t.Fatalf("%+v", ar)
		}
	}
	aliases, err := h.e.Store.Q.ListAliases(h.ctx, 1)
	if err != nil || len(aliases) != 0 || h.wf.Creates != creates || h.wf.Updates != updates {
		t.Fatalf("aliases %v %v, creates %d→%d, updates %d→%d", aliases, err, creates, h.wf.Creates, updates, h.wf.Updates)
	}
}
