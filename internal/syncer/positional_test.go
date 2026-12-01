package syncer

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// posTx is a booked row whose reference is its booking date and position in
// the day, as some banks send it.
func posTx(pos int, date, amount, dir, text string) eb.Transaction {
	return btx(fmt.Sprintf("%sT00:00:00-%d", date, pos), date, amount, dir, text)
}

// legacyPositionalIDs rewrites the ledger of bank account 1 and its
// activities to the ids earlier versions built from such references,
// r:<reference>:<booking date>, as a database from before the upgrade holds.
func legacyPositionalIDs(t *testing.T, h *harness) {
	t.Helper()
	q := h.e.Store.Q
	es, err := q.ListLedgerEntries(h.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	key := normalize.AccountKey("hash-1", "EUR")
	for _, e := range es {
		var r normalize.Record
		if err := json.Unmarshal([]byte(e.RecordJson), &r); err != nil || r.EntryReference == "" {
			t.Fatalf("entry %d: %v %+v", e.ID, err, r)
		}
		r.ID, r.Derived = "r:"+r.EntryReference+":"+r.BookingDate, false
		js, _ := json.Marshal(r)
		src := normalize.SourceRecordID(key, r.ID)
		if _, err := h.e.Store.DB.Exec(`UPDATE ledger_entries SET record_id = ?, source_record_id = ?, record_json = ? WHERE id = ?`,
			r.ID, src, string(js), e.ID); err != nil {
			t.Fatal(err)
		}
		if e.WfActivityID == nil {
			continue
		}
		h.wf.Rekey(*e.WfActivityID, src, wf.SourceRecordKey("wf-cash", src), []string{r.ID})
	}
	// An older sidecar kept no content baselines (migration 14 starts them
	// empty).
	if _, err := h.e.Store.DB.Exec(`UPDATE wf_activity_state SET baseline_owned_json = NULL`); err != nil {
		t.Fatal(err)
	}
}

func posDay() []eb.Transaction {
	return []eb.Transaction{posTx(0, "2026-11-10", "-40", "DBIT", "invoice"), posTx(1, "2026-11-10", "5", "CRDT", "refill"),
		posTx(2, "2026-11-10", "-3", "DBIT", "coffee"), posTx(3, "2026-11-10", "-3", "DBIT", "coffee")}
}

// A late row inserted at the start of a day shifts every position: the
// other rows stay matched, the late one is imported, nothing is flagged.
func TestPositionalRenumberingNoConflict(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{posDay()}
	h.run(t, attended)
	var shifted []eb.Transaction
	for i, tx := range append([]eb.Transaction{posTx(0, "2026-11-10", "7", "CRDT", "late card")}, posDay()...) {
		tx.EntryReference = fmt.Sprintf("2026-11-10T00:00:00-%d", i)
		shifted = append(shifted, tx)
	}
	h.bank.pages = [][]eb.Transaction{shifted}
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, scheduled)
	if ar.Created != 1 || ar.Conflicts != 0 || ar.Unchanged != 4 || h.wf.Creates != 5 || h.wf.Updates != 0 {
		t.Fatalf("%+v creates=%d updates=%d", ar, h.wf.Creates, h.wf.Updates)
	}
}

// After the upgrade, rows imported under the old reference-based ids are
// matched by content once, then by their new ids; nothing is written.
func TestLegacyPositionalLedgerMigrates(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{posDay()}
	h.run(t, attended)
	legacyPositionalIDs(t, h)
	creates, updates := h.wf.Creates, h.wf.Updates
	for i, want := range []int{4, 0} {
		*h.now = h.now.Add(12 * time.Hour)
		h.bank.pages = [][]eb.Transaction{posDay()}
		ar := h.run(t, scheduled)
		if ar.Rekeyed != want || ar.Unchanged != 4 || ar.Created != 0 || ar.Conflicts != 0 {
			t.Fatalf("run %d: %+v", i+1, ar)
		}
	}
	if h.wf.Creates != creates || h.wf.Updates != updates {
		t.Fatalf("Wealthfolio writes: creates %d→%d, updates %d→%d", creates, h.wf.Creates, updates, h.wf.Updates)
	}
}

// A row the user excluded, or deleted in Wealthfolio, before the upgrade is
// not imported again under its new id.
func TestLegacyExcludedOrDeletedPositionalRowsStayOut(t *testing.T) {
	t.Parallel()
	for _, state := range []string{StateSkippedByUser, StateDeletedInWF} {
		t.Run(state, func(t *testing.T) {
			h := setup(t, "CASH", "wf-cash", "EUR")
			h.bank.pages = [][]eb.Transaction{posDay()[:1]}
			h.run(t, attended)
			legacyPositionalIDs(t, h)
			if _, err := h.e.Store.DB.Exec(`UPDATE ledger_entries SET state = ?`, state); err != nil {
				t.Fatal(err)
			}
			h.wf.DeleteByComment("invoice")
			*h.now = h.now.Add(12 * time.Hour)
			h.bank.pages = [][]eb.Transaction{posDay()[:1]}
			ar := h.run(t, scheduled)
			if ar.Created != 0 || ar.Conflicts != 0 || h.wf.Creates != 1 {
				t.Fatalf("%+v creates=%d", ar, h.wf.Creates)
			}
		})
	}
}

// actsOn counts the activities dated day.
func actsOn(h *harness, day string) int {
	n := 0
	for _, a := range h.wf.All() {
		if wf.LocalDay(a.Date, time.UTC) == day {
			n++
		}
	}
	return n
}

// The bank moves two booked rows to the next day, which renumbers the
// rest of the day: the imported activities move with them; nothing is
// imported twice and nothing is flagged.
func TestPositionalRedatedPairMovesActivities(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{posTx(0, "2026-11-10", "-78.5", "DBIT", "invoice"), posTx(1, "2026-11-10", "78.5", "CRDT", "invoice paid"),
		posTx(2, "2026-11-10", "5", "CRDT", "refill")}}
	h.run(t, attended)
	moved := []eb.Transaction{posTx(0, "2026-11-10", "5", "CRDT", "refill"),
		posTx(0, "2026-11-11", "-78.5", "DBIT", "invoice"), posTx(1, "2026-11-11", "78.5", "CRDT", "invoice paid")}
	h.bank.pages = [][]eb.Transaction{moved}
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, scheduled)
	if ar.Created != 0 || ar.Conflicts != 0 || ar.Redated != 2 || h.wf.Creates != 3 || actsOn(h, "2026-11-11") != 2 || actsOn(h, "2026-11-10") != 1 {
		t.Fatalf("%+v creates=%d on 11-11: %d", ar, h.wf.Creates, actsOn(h, "2026-11-11"))
	}
	updates := h.wf.Updates
	h.bank.pages = [][]eb.Transaction{moved}
	*h.now = h.now.Add(12 * time.Hour)
	if ar := h.run(t, scheduled); ar.Redated != 0 || ar.Unchanged != 3 || h.wf.Updates != updates {
		t.Fatalf("next run: %+v, updates %d→%d", ar, updates, h.wf.Updates)
	}
}

// The same, on a ledger imported before the upgrade under reference ids.
func TestLegacyPositionalRedateMigratesAndMoves(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{posTx(0, "2026-11-10", "-78.5", "DBIT", "invoice"), posTx(1, "2026-11-10", "78.5", "CRDT", "invoice paid"),
		posTx(2, "2026-11-10", "5", "CRDT", "refill")}}
	h.run(t, attended)
	legacyPositionalIDs(t, h)
	h.bank.pages = [][]eb.Transaction{{posTx(0, "2026-11-10", "5", "CRDT", "refill"),
		posTx(0, "2026-11-11", "-78.5", "DBIT", "invoice"), posTx(1, "2026-11-11", "78.5", "CRDT", "invoice paid")}}
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, scheduled)
	if ar.Created != 0 || ar.Conflicts != 0 || ar.Redated != 2 || ar.Rekeyed != 1 || h.wf.Creates != 3 || actsOn(h, "2026-11-11") != 2 {
		t.Fatalf("%+v creates=%d", ar, h.wf.Creates)
	}
}

// A bank with stable references that changes a booking date: the reference
// id includes the date, so the row is new by id but matched as moved.
func TestStableReferenceRedateMoves(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "-12", "DBIT", "subscription")}}
	h.run(t, attended)
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-11", "-12", "DBIT", "subscription")}}
	*h.now = h.now.Add(12 * time.Hour)
	if ar := h.run(t, scheduled); ar.Created != 0 || ar.Conflicts != 0 || ar.Redated != 1 || actsOn(h, "2026-11-11") != 1 {
		t.Fatalf("%+v", ar)
	}
}

// A moved row the user edited keeps the user's date; the move is reported
// once, not on every sync.
func TestRedateUserEditedRaisesEconomics(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "-12", "DBIT", "subscription")}}
	h.run(t, attended)
	userEdit(h.wf, "act1", "my note")
	for i := range 2 {
		h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-11", "-12", "DBIT", "subscription")}}
		*h.now = h.now.Add(12 * time.Hour)
		ar := h.run(t, scheduled)
		if ar.Created != 0 || ar.Redated != 0 || actsOn(h, "2026-11-10") != 1 || len(openIssues(t, h, "economics")) != 1 {
			t.Fatalf("run %d: %+v, issues %d", i+1, ar, len(openIssues(t, h, "economics")))
		}
	}
}

// heldRedate syncs a row that may be either of two imported rows the bank
// could have moved (entries 1 and 2), and returns its held entry.
func heldRedate(t *testing.T) (*harness, int64) {
	t.Helper()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("A", "2026-11-10", "-3", "DBIT", "coffee"), btx("B", "2026-11-12", "-3", "DBIT", "coffee")}}
	h.run(t, attended)
	h.bank.pages = [][]eb.Transaction{{btx("C", "2026-11-11", "-3", "DBIT", "coffee")}}
	*h.now = h.now.Add(12 * time.Hour)
	h.run(t, scheduled)
	iss := openIssues(t, h, IssueRedate)
	if len(iss) != 1 || iss[0].LedgerEntryID == nil {
		t.Fatalf("issues %+v", iss)
	}
	return h, *iss[0].LedgerEntryID
}

func TestResolveRedateMovesChosenActivity(t *testing.T) {
	t.Parallel()
	h, held := heldRedate(t)
	if err := h.e.Resolve(h.ctx, held, ResolveRedate, 2); err != nil {
		t.Fatal(err)
	}
	if d := wf.LocalDay(h.wf.Get("act2").Date, time.UTC); d != "2026-11-11" || len(openIssues(t, h, IssueRedate)) != 0 || h.wf.Creates != 2 {
		t.Fatalf("act2 on %s, issues %d, creates %d", d, len(openIssues(t, h, IssueRedate)), h.wf.Creates)
	}
	if _, err := h.e.Store.Q.GetLedgerEntry(h.ctx, held); err == nil {
		t.Fatal("held entry kept")
	}
	*h.now = h.now.Add(12 * time.Hour)
	h.bank.pages = [][]eb.Transaction{{btx("A", "2026-11-10", "-3", "DBIT", "coffee"), btx("C", "2026-11-11", "-3", "DBIT", "coffee")}}
	if ar := h.run(t, scheduled); ar.Created != 0 || ar.Conflicts != 0 || ar.Unchanged != 2 {
		t.Fatalf("next run: %+v", ar)
	}
}

func TestResolveRedateRejectsWrongTarget(t *testing.T) {
	t.Parallel()
	h, held := heldRedate(t)
	h.bank.pages = [][]eb.Transaction{{btx("D", "2026-11-11", "-4", "DBIT", "tea"), btx("E", "2026-11-01", "-3", "DBIT", "coffee")}}
	h.run(t, scheduled)
	es, _ := h.e.Store.Q.ListLedgerEntries(h.ctx, 1)
	for _, e := range es {
		if e.RecordID == "r:D:2026-11-11" || e.RecordID == "r:E:2026-11-01" || e.ID == held {
			if err := h.e.Resolve(h.ctx, held, ResolveRedate, e.ID); err == nil {
				t.Errorf("moved onto %s", e.RecordID)
			}
		}
	}
}

// A row that may be either of two imported rows the bank could have moved
// is held, with both as candidates; nothing is created or moved.
func TestAmbiguousRedateIsHeld(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("A", "2026-11-10", "-3", "DBIT", "coffee"), btx("B", "2026-11-12", "-3", "DBIT", "coffee")}}
	h.run(t, attended)
	h.bank.pages = [][]eb.Transaction{{btx("C", "2026-11-11", "-3", "DBIT", "coffee")}}
	*h.now = h.now.Add(12 * time.Hour)
	ar := h.run(t, scheduled)
	iss := openIssues(t, h, IssueRedate)
	if ar.Created != 0 || ar.Redated != 0 || ar.Conflicts != 1 || len(iss) != 1 || iss[0].DetailJson == nil ||
		detailValue(*iss[0].DetailJson, "targets") != "1,2" || h.wf.Creates != 2 || h.wf.Updates != 0 {
		t.Fatalf("%+v issues %+v", ar, iss)
	}
}

// An imported row the bank changed waits for the user, which holds the
// account's checkpoint back. Once the user deletes its activity in
// Wealthfolio, the row is recorded as deleted, its issue is closed and the
// checkpoint moves on.
func TestDeletedChangedRowReleasesCheckpoint(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	keep := btx("K1", "2026-11-09", "-2", "DBIT", "bakery")
	h.bank.pages = [][]eb.Transaction{{keep, btx("E1", "2026-11-10", "-10", "DBIT", "subscription")}}
	h.run(t, attended)
	h.bank.pages = [][]eb.Transaction{{keep, btx("E1", "2026-11-10", "-11", "DBIT", "subscription")}}
	*h.now = h.now.Add(12 * time.Hour)
	if ar := h.run(t, scheduled); ar.Conflicts != 1 || len(openIssues(t, h, "changed")) != 1 {
		t.Fatalf("change not held: %+v", ar)
	}
	h.wf.DeleteByComment("subscription")
	*h.now = h.now.Add(24 * time.Hour)
	ar := h.run(t, scheduled)
	en, err := h.e.Store.Q.GetLedgerEntryByRecord(h.ctx, db.GetLedgerEntryByRecordParams{BankAccountID: 1, RecordID: "r:E1:2026-11-10"})
	if err != nil || en.State != StateDeletedInWF || len(openIssues(t, h, "changed")) != 0 || ar.Checkpoint != "2026-11-19" {
		t.Fatalf("state %s %v, issues %d, report %+v", en.State, err, len(openIssues(t, h, "changed")), ar)
	}
}

// A ledger rebuilt from Wealthfolio before the upgrade (rows without their
// description) is matched by amount and day where that cannot be wrong.
func TestRebuiltLegacyPositionalLedgerMigrates(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{posDay()}
	h.run(t, attended)
	legacyPositionalIDs(t, h)
	if _, err := h.e.Store.DB.Exec(`DELETE FROM ledger_aliases; DELETE FROM ledger_entries`); err != nil {
		t.Fatal(err)
	}
	if res, err := h.e.RebuildLedger(h.ctx, 1); err != nil || res.Added != 4 {
		t.Fatalf("rebuild: %+v %v", res, err)
	}
	*h.now = h.now.Add(12 * time.Hour)
	h.bank.pages = [][]eb.Transaction{posDay()}
	ar := h.run(t, scheduled)
	if ar.Rekeyed != 4 || ar.Created != 0 || ar.Conflicts != 0 || h.wf.Creates != 4 {
		t.Fatalf("%+v creates=%d", ar, h.wf.Creates)
	}
}

// Asked explicitly, the move applies even to an activity the user edited.
func TestResolveRedateMovesAnEditedActivity(t *testing.T) {
	t.Parallel()
	h, held := heldRedate(t)
	userEdit(h.wf, "act2", "my note")
	if err := h.e.Resolve(h.ctx, held, ResolveRedate, 2); err != nil {
		t.Fatal(err)
	}
	if d := wf.LocalDay(h.wf.Get("act2").Date, time.UTC); d != "2026-11-11" {
		t.Fatalf("edited activity stayed on %s", d)
	}
}

// An activity the user edited stays edited after the sidecar updated only
// its status: when the bank later moves the row, the user's notes and date
// are kept and the move is reported instead.
func TestEditedActivityStaysEditedAfterBooking(t *testing.T) {
	t.Parallel()
	h := pendingHarness(t)
	h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-10", "-25", "Corner shop")}}
	h.run(t, attended)
	userEdit(h.wf, "act1", "my note")
	*h.now = h.now.Add(12 * time.Hour)
	h.bank.pages = [][]eb.Transaction{{btxCP("B1", "2026-11-10", "-25", "Corner shop")}}
	if ar := h.run(t, scheduled); ar.Promoted != 1 {
		t.Fatalf("not booked: %+v", ar)
	}
	*h.now = h.now.Add(12 * time.Hour)
	h.bank.pages = [][]eb.Transaction{{btxCP("B1", "2026-11-11", "-25", "Corner shop")}}
	ar := h.run(t, scheduled)
	a := h.wf.Get("act1")
	if a.Comment == nil || *a.Comment != "my note" || wf.LocalDay(a.Date, time.UTC) != "2026-11-10" || ar.Redated != 0 {
		t.Fatalf("edited activity rewritten: notes %v, date %s, report %+v", a.Comment, a.Date, ar)
	}
}

// Moving a held row onto an activity the user edited changes its date only.
func TestResolveRedateKeepsTheUsersNotes(t *testing.T) {
	t.Parallel()
	h, held := heldRedate(t)
	userEdit(h.wf, "act2", "my note")
	if err := h.e.Resolve(h.ctx, held, ResolveRedate, 2); err != nil {
		t.Fatal(err)
	}
	a := h.wf.Get("act2")
	if wf.LocalDay(a.Date, time.UTC) != "2026-11-11" || a.Comment == nil || *a.Comment != "my note" {
		t.Fatalf("date %s, notes %v", a.Date, a.Comment)
	}
}
