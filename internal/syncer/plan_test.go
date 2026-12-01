package syncer

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

var planNow = time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

func rec(id, status, date, amount, cp string) normalize.Record {
	r := normalize.Record{ID: id, Status: status, Direction: normalize.Debit, Amount: decimal.RequireFromString(amount),
		Currency: "EUR", Date: date, Counterparty: cp, CounterpartyNorm: strings.ToLower(cp)}
	r.Fingerprint = fmt.Sprintf("%s|%s|%s", r.Date, r.Amount, r.Direction)
	return r
}

func entry(id int64, recordID, status, state, date, amount, cp string, lastSeenDaysAgo int, missed int64) db.LedgerEntry {
	r := rec(recordID, "BOOK", date, amount, cp)
	cpn := strings.ToLower(cp)
	return db.LedgerEntry{ID: id, BankAccountID: 1, RecordID: recordID, Status: status, State: state,
		Fingerprint: r.Fingerprint, TxDate: date, Amount: r.Amount.String(), Direction: normalize.Debit,
		CounterpartyNorm: &cpn, LastSeenAt: planNow.AddDate(0, 0, -lastSeenDaysAgo).Format(time.RFC3339),
		MissedCompleteFetches: missed, WfActivityID: &[]string{fmt.Sprintf("act%d", id)}[0]}
}

func input(recs []normalize.Record, entries []db.LedgerEntry) PlanInput {
	return PlanInput{Records: recs, Entries: entries, Aliases: map[string]int64{}, Complete: true,
		CoverFrom: "2026-11-01", CoverTo: "2026-11-18", ImportPending: true, MatchWindowDays: 7,
		VanishAfterDays: 10, Now: planNow}
}

// summary renders actions compactly: kind:rec→entry(+alias).
func summary(p Plan) string {
	names := map[ActionKind]string{ActCreate: "create", ActPromote: "promote", ActUpdatePending: "update",
		ActVoid: "void", ActConflict: "conflict", ActMiss: "miss", ActAlias: "alias", ActRedate: "redate"}
	var parts []string
	for _, a := range p.Actions {
		s := names[a.Kind] + ":"
		if a.Rec != nil {
			s += a.Rec.ID
		}
		if a.Entry != nil {
			s += fmt.Sprintf("→%d", a.Entry.ID)
		}
		if a.Alias != "" {
			s += "+" + a.Alias
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}

const (
	P = wf.StatusPending
	B = wf.StatusPosted
	V = wf.StatusVoid
)

func TestPlanRules(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		recs    []normalize.Record
		entries []db.LedgerEntry
		mod     func(*PlanInput)
		want    string
	}{
		{"new booked and pending are created",
			[]normalize.Record{rec("b1", "BOOK", "2026-11-10", "5", "Shop"), rec("p1", "PDNG", "2026-11-17", "7", "Cafe")},
			nil, nil, "create:b1 create:p1"},
		{"pending not imported when disabled",
			[]normalize.Record{rec("p1", "PDNG", "2026-11-17", "7", "Cafe")},
			nil, func(in *PlanInput) { in.ImportPending = false }, ""},
		{"known posted unchanged",
			[]normalize.Record{rec("b1", "BOOK", "2026-11-10", "5", "Shop")},
			[]db.LedgerEntry{entry(1, "b1", B, StateWritten, "2026-11-10", "5", "Shop", 1, 0)}, nil, ""},
		{"booked economics changed is a conflict",
			[]normalize.Record{rec("b1", "BOOK", "2026-11-10", "6", "Shop")},
			[]db.LedgerEntry{entry(1, "b1", B, StateWritten, "2026-11-10", "5", "Shop", 1, 0)}, nil, "conflict:b1→1"},
		{"pending booked with the same id is promoted",
			[]normalize.Record{rec("x", "BOOK", "2026-11-12", "7", "Cafe")},
			[]db.LedgerEntry{entry(1, "x", P, StateWritten, "2026-11-10", "7", "Cafe", 1, 0)}, nil, "promote:x→1"},
		{"pending booked under a new id pairs by amount and date",
			[]normalize.Record{rec("new", "BOOK", "2026-11-14", "7", "Cafe")},
			[]db.LedgerEntry{entry(1, "old", P, StateWritten, "2026-11-10", "7", "Cafe", 1, 0)}, nil, "promote:new→1+new"},
		{"booked and stale pending copy in the same response: booked wins",
			[]normalize.Record{rec("old", "PDNG", "2026-11-10", "7", "Cafe"), rec("new", "BOOK", "2026-11-14", "7", "Cafe")},
			[]db.LedgerEntry{entry(1, "old", P, StateWritten, "2026-11-10", "7", "Cafe", 1, 0)}, nil, "promote:new→1+new"},
		{"pairing prefers the pending row that vanished",
			[]normalize.Record{rec("p2", "PDNG", "2026-11-11", "7", "Cafe"), rec("new", "BOOK", "2026-11-12", "7", "Cafe")},
			[]db.LedgerEntry{entry(1, "p1", P, StateWritten, "2026-11-11", "7", "Cafe", 1, 0),
				entry(2, "p2", P, StateWritten, "2026-11-11", "7", "Cafe", 1, 0)}, nil, "promote:new→1+new"},
		{"still-listed pending of another counterparty is never consumed",
			[]normalize.Record{rec("p1", "PDNG", "2026-11-12", "10", "Cafe"), rec("b1", "BOOK", "2026-11-13", "10", "Fuel")},
			[]db.LedgerEntry{entry(1, "p1", P, StateWritten, "2026-11-12", "10", "Cafe", 1, 0)}, nil, "create:b1"},
		{"ambiguous pairing is held as a conflict, candidates not voided",
			[]normalize.Record{rec("new", "BOOK", "2026-11-12", "7", "Cafe")},
			[]db.LedgerEntry{entry(1, "p1", P, StateWritten, "2026-11-11", "7", "Cafe", 20, 1),
				entry(2, "p2", P, StateWritten, "2026-11-13", "7", "Cafe", 20, 1)}, nil, "conflict:new"},
		{"different amount does not pair: created, old pending voided after the rules",
			[]normalize.Record{rec("new", "BOOK", "2026-11-12", "9.50", "Hotel")},
			[]db.LedgerEntry{entry(1, "p1", P, StateWritten, "2026-11-05", "7", "Hotel", 11, 1)}, nil, "create:new void:→1"},
		{"pending amount change pairs on counterparty and date",
			[]normalize.Record{rec("d:new", "PDNG", "2026-11-11", "9.50", "Hotel")},
			[]db.LedgerEntry{entry(1, "d:old", P, StateWritten, "2026-11-10", "7", "Hotel", 1, 0)}, nil, "update:d:new→1+d:new"},
		{"pending amount change ambiguous: held, nothing voided",
			[]normalize.Record{rec("d:a", "PDNG", "2026-11-11", "9", "Hotel"), rec("d:b", "PDNG", "2026-11-11", "8", "Hotel")},
			[]db.LedgerEntry{entry(1, "d:old", P, StateWritten, "2026-11-10", "7", "Hotel", 20, 1)}, nil, "conflict:d:b conflict:d:a"},
		{"pending amount change on the same id updates in place",
			[]normalize.Record{rec("x", "PDNG", "2026-11-10", "9", "Hotel")},
			[]db.LedgerEntry{entry(1, "x", P, StateWritten, "2026-11-10", "7", "Hotel", 1, 0)}, nil, "update:x→1"},
		{"vanished pending: first miss only",
			nil, []db.LedgerEntry{entry(1, "p1", P, StateWritten, "2026-11-10", "7", "Cafe", 1, 0)}, nil, "miss:→1"},
		{"vanished pending: second miss but too recent",
			nil, []db.LedgerEntry{entry(1, "p1", P, StateWritten, "2026-11-10", "7", "Cafe", 3, 1)}, nil, "miss:→1"},
		{"vanished pending: voided after 2 misses and 10 days",
			nil, []db.LedgerEntry{entry(1, "p1", P, StateWritten, "2026-11-01", "7", "Cafe", 11, 1)}, nil, "void:→1"},
		{"incomplete fetch never counts a miss",
			nil, []db.LedgerEntry{entry(1, "p1", P, StateWritten, "2026-11-01", "7", "Cafe", 11, 1)},
			func(in *PlanInput) { in.Complete = false }, ""},
		{"pending outside the covered window is not a miss",
			nil, []db.LedgerEntry{entry(1, "p1", P, StateWritten, "2026-10-01", "7", "Cafe", 11, 1)}, nil, ""},
		{"voided row booked later is restored",
			[]normalize.Record{rec("p1", "BOOK", "2026-11-12", "7", "Cafe")},
			[]db.LedgerEntry{entry(1, "p1", V, StateVoided, "2026-11-10", "7", "Cafe", 15, 2)}, nil, "promote:p1→1"},
		{"voided row pending again is restored to pending",
			[]normalize.Record{rec("p1", "PDNG", "2026-11-10", "7", "Cafe")},
			[]db.LedgerEntry{entry(1, "p1", V, StateVoided, "2026-11-10", "7", "Cafe", 15, 2)}, nil, "update:p1→1"},
		{"pending copy of an already posted row is superseded",
			[]normalize.Record{rec("x", "PDNG", "2026-11-10", "7", "Cafe")},
			[]db.LedgerEntry{entry(1, "x", B, StateWritten, "2026-11-10", "7", "Cafe", 1, 0)}, nil, ""},
		{"user-deleted and skipped rows are never recreated",
			[]normalize.Record{rec("a", "BOOK", "2026-11-10", "1", "A"), rec("b", "BOOK", "2026-11-10", "2", "B")},
			[]db.LedgerEntry{entry(1, "a", B, StateDeletedInWF, "2026-11-10", "1", "A", 1, 0),
				entry(2, "b", B, StateSkippedByUser, "2026-11-10", "2", "B", 1, 0)}, nil, ""},
		{"unresolved entries are retried, from the response or the ledger",
			[]normalize.Record{rec("a", "BOOK", "2026-11-10", "1", "A")},
			[]db.LedgerEntry{entry(1, "a", B, StateInvalid, "2026-11-10", "1", "A", 1, 0),
				entry(2, "gone", B, StateWriteFailed, "2026-11-10", "2", "B", 1, 0)}, nil, "create:a→1 create:→2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := input(tc.recs, tc.entries)
			if tc.mod != nil {
				tc.mod(&in)
			}
			if got := summary(BuildPlan(in)); got != tc.want {
				t.Fatalf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestPlanAliasLookup(t *testing.T) {
	t.Parallel()
	// A booked ID recorded as an alias is recognised on later runs.
	in := input([]normalize.Record{rec("new", "BOOK", "2026-11-14", "7", "Cafe")},
		[]db.LedgerEntry{entry(1, "old", B, StateWritten, "2026-11-14", "7", "Cafe", 1, 0)})
	in.Entries[0].Fingerprint = in.Records[0].Fingerprint
	in.Aliases["new"] = 1
	p := BuildPlan(in)
	if summary(p) != "" || p.Unchanged != 1 {
		t.Fatalf("plan %q unchanged %d", summary(p), p.Unchanged)
	}
}

func TestBaseID(t *testing.T) {
	t.Parallel()
	for id, want := range map[string]string{
		"r:SO-RENT:2026-11-06":    "r:SO-RENT:2026-11-06",
		"r:SO-RENT:2026-11-06-2":  "r:SO-RENT:2026-11-06",
		"r:INV-2026:2026-11-06-3": "r:INV-2026:2026-11-06",
		"d:0123abcd":              "d:0123abcd",
		"d:0123abcd-12":           "d:0123abcd",
		"r:REF-2:2026-11-06":      "r:REF-2:2026-11-06", // a reference ending in -2 is not a suffix
	} {
		if got := baseID(id); got != want {
			t.Errorf("baseID(%q) = %q, want %q", id, got, want)
		}
	}
}

// recT is a booked record with a description, as the bank sends it.
func recT(id, date, amount, dir, text string) normalize.Record {
	r := normalize.Record{ID: id, Derived: strings.HasPrefix(id, "d:"), Status: "BOOK", Direction: dir,
		Amount: decimal.RequireFromString(amount), Currency: "EUR", Date: date, BookingDate: date, Remittance: []string{text}}
	if !r.Derived {
		r.EntryReference = strings.Split(id, ":")[1]
	}
	r.Fingerprint = fmt.Sprintf("%s|%s|%s", r.Date, r.Amount, r.Direction)
	return r
}

// entryOf is the posted ledger entry imported from r, in the given state.
func entryOf(id int64, r normalize.Record, state string) db.LedgerEntry {
	js, _ := json.Marshal(r)
	e := db.LedgerEntry{ID: id, BankAccountID: 1, RecordID: r.ID, Status: B, State: state, Fingerprint: r.Fingerprint,
		TxDate: r.Date, Amount: r.Amount.String(), Direction: r.Direction, LastSeenAt: planNow.Format(time.RFC3339),
		RecordJson: string(js)}
	if state == StateWritten || state == StateConfirmed || state == StateDeletedInWF {
		e.WfActivityID = &[]string{fmt.Sprintf("act%d", id)}[0]
	}
	if r.CounterpartyNorm != "" {
		e.CounterpartyNorm = &r.CounterpartyNorm
	}
	return e
}

// Booked records the ledger knows under another id are paired with their
// entry by content (date, amount, direction and description), identical rows
// by count, before anything is created or reported as changed.
func TestPlanContentPairing(t *testing.T) {
	t.Parallel()
	const d = "2026-11-10"
	cr, db_ := normalize.Credit, normalize.Debit
	changed := entryOf(9, recT("r:P9:"+d, d, "40", db_, "facture"), StateConflict)
	changed.Fingerprint = "other" // a "changed" hold keeps the bank's new row, not its own
	cases := []struct {
		name      string
		recs      []normalize.Record
		entries   []db.LedgerEntry
		want      string
		unchanged int
	}{
		{name: "an entry whose own id came back stays with it: a renumbering is reported, not guessed",
			recs: []normalize.Record{recT("r:P0:"+d, d, "7", cr, "new row"), recT("r:P1:"+d, d, "40", db_, "facture"),
				recT("r:P2:"+d, d, "5", cr, "refill")},
			entries: []db.LedgerEntry{entryOf(1, recT("r:P0:"+d, d, "40", db_, "facture"), StateWritten),
				entryOf(2, recT("r:P1:"+d, d, "5", cr, "refill"), StateWritten)},
			want: "conflict:r:P0:2026-11-10→1 conflict:r:P1:2026-11-10→2 create:r:P2:2026-11-10"},
		{name: "a row changed under its own id keeps its entry; an identical new row is new",
			recs:    []normalize.Record{recT("r:A:"+d, d, "11", db_, "coffee"), recT("r:C:"+d, d, "10", db_, "coffee")},
			entries: []db.LedgerEntry{entryOf(1, recT("r:A:"+d, d, "10", db_, "coffee"), StateWritten)},
			want:    "conflict:r:A:2026-11-10→1 create:r:C:2026-11-10"},
		{name: "no description is no evidence: held as a lookalike",
			recs:    []normalize.Record{recT("d:new", d, "10", db_, "")},
			entries: []db.LedgerEntry{entryOf(1, recT("d:old", d, "10", db_, ""), StateWritten)},
			want:    "conflict:d:new"},
		{name: "unchanged row pairs with itself, no alias",
			recs:    []normalize.Record{recT("r:A:"+d, d, "40", db_, "facture")},
			entries: []db.LedgerEntry{entryOf(1, recT("r:A:"+d, d, "40", db_, "facture"), StateWritten)}, unchanged: 1},
		{name: "same-day refunds of one amount pair by description, never swap",
			recs: []normalize.Record{recT("d:x1", d, "9.72", cr, "refund B"), recT("d:x2", d, "9.72", cr, "refund A")},
			entries: []db.LedgerEntry{entryOf(1, recT("r:P0:"+d, d, "9.72", cr, "refund A"), StateWritten),
				entryOf(2, recT("r:P1:"+d, d, "9.72", cr, "refund B"), StateWritten)},
			want: "alias:d:x1→2+d:x1 alias:d:x2→1+d:x2", unchanged: 2},
		{name: "identical rows pair by count, 2 for 2",
			recs:    []normalize.Record{recT("d:c", d, "3", db_, "coffee"), recT("d:c-2", d, "3", db_, "coffee")},
			entries: []db.LedgerEntry{entryOf(1, recT("r:P0:"+d, d, "3", db_, "coffee"), StateWritten), entryOf(2, recT("r:P1:"+d, d, "3", db_, "coffee"), StateConfirmed)},
			want:    "alias:d:c→1+d:c alias:d:c-2→2+d:c-2", unchanged: 2},
		{name: "identical rows pair by count, 3 for 2: one is new",
			recs: []normalize.Record{recT("d:c", d, "3", db_, "coffee"), recT("d:c-2", d, "3", db_, "coffee"),
				recT("d:c-3", d, "3", db_, "coffee")},
			entries: []db.LedgerEntry{entryOf(1, recT("r:P0:"+d, d, "3", db_, "coffee"), StateWritten), entryOf(2, recT("r:P1:"+d, d, "3", db_, "coffee"), StateWritten)},
			want:    "alias:d:c→1+d:c alias:d:c-2→2+d:c-2 create:d:c-3", unchanged: 2},
		{name: "identical rows pair by count, 1 for 2: nothing removed",
			recs:    []normalize.Record{recT("d:c", d, "3", db_, "coffee")},
			entries: []db.LedgerEntry{entryOf(1, recT("r:P0:"+d, d, "3", db_, "coffee"), StateWritten), entryOf(2, recT("r:P1:"+d, d, "3", db_, "coffee"), StateWritten)},
			want:    "alias:d:c→1+d:c", unchanged: 1},
		{name: "same day and amount but another description is held as a lookalike",
			recs:    []normalize.Record{recT("d:t", d, "3", db_, "tea")},
			entries: []db.LedgerEntry{entryOf(1, recT("r:P0:"+d, d, "3", db_, "coffee"), StateWritten)},
			want:    "conflict:d:t"},
		{name: "skipped, deleted and held rows relink, never recreated",
			recs: []normalize.Record{recT("d:s", d, "1", db_, "skipped one"), recT("d:x", d, "2", db_, "deleted one"),
				recT("d:h", d, "3", db_, "held one")},
			entries: []db.LedgerEntry{entryOf(1, recT("r:P0:"+d, d, "1", db_, "skipped one"), StateSkippedByUser),
				entryOf(2, recT("r:P1:"+d, d, "2", db_, "deleted one"), StateDeletedInWF),
				entryOf(3, recT("r:P2:"+d, d, "3", db_, "held one"), StateConflict)},
			want: "alias:d:s→1+d:s alias:d:x→2+d:x alias:d:h→3+d:h", unchanged: 3},
		{name: "a row still to retry keeps its own id, so it is not created twice",
			recs: []normalize.Record{recT("d:w", d, "8", db_, "to retry"), recT("d:v", d, "6", db_, "invalid one")},
			entries: []db.LedgerEntry{entryOf(1, recT("r:P0:"+d, d, "8", db_, "to retry"), StateWriteFailed),
				entryOf(2, recT("r:P1:"+d, d, "6", db_, "invalid one"), StateInvalid)},
			want: "create:r:P1:2026-11-10→2+d:v create:r:P0:2026-11-10→1+d:w"},
		{name: "a changed-row hold is never paired by the row it holds",
			recs:    []normalize.Record{recT("d:n", d, "40", db_, "facture")},
			entries: []db.LedgerEntry{changed},
			want:    "create:d:n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := BuildPlan(input(slices.Clone(tc.recs), slices.Clone(tc.entries)))
			if got := summary(p); got != tc.want || p.Unchanged != tc.unchanged {
				t.Fatalf("got %q (unchanged %d), want %q (unchanged %d)", got, p.Unchanged, tc.want, tc.unchanged)
			}
			rev := slices.Clone(tc.recs)
			slices.Reverse(rev)
			if got := summary(BuildPlan(input(rev, slices.Clone(tc.entries)))); got != tc.want {
				t.Fatalf("depends on record order: %q", got)
			}
		})
	}
}

// A booked row the bank moved to another day (up to RedateWindowDays) is the
// row already imported: it moves when exactly one imported row fits, with
// the same description; anything less certain is held for the user.
func TestPlanRedate(t *testing.T) {
	t.Parallel()
	const d1, d2 = "2026-11-10", "2026-11-11"
	cr, dr := normalize.Credit, normalize.Debit
	pending := entry(5, "r:PEND:2026-11-09", P, StateWritten, "2026-11-09", "40", "", 0, 0)
	pending.Direction = dr
	cases := []struct {
		name    string
		recs    []normalize.Record
		entries []db.LedgerEntry
		want    string
		targets int
	}{
		{name: "one candidate moves",
			recs:    []normalize.Record{recT("d:a2", d2, "40", dr, "invoice")},
			entries: []db.LedgerEntry{entryOf(1, recT("d:a1", d1, "40", dr, "invoice"), StateWritten)},
			want:    "redate:d:a2→1+d:a2"},
		{name: "both sides of a pair move",
			recs: []normalize.Record{recT("d:o2", d2, "78.5", dr, "invoice"), recT("d:i2", d2, "78.5", cr, "invoice paid")},
			entries: []db.LedgerEntry{entryOf(1, recT("d:o1", d1, "78.5", dr, "invoice"), StateWritten),
				entryOf(2, recT("d:i1", d1, "78.5", cr, "invoice paid"), StateConfirmed)},
			want: "redate:d:i2→2+d:i2 redate:d:o2→1+d:o2"},
		{name: "same id, only the date changed: moves without an alias",
			recs:    []normalize.Record{recT("d:a", d2, "40", dr, "invoice")},
			entries: []db.LedgerEntry{entryOf(1, recT("d:a", d1, "40", dr, "invoice"), StateWritten)},
			want:    "redate:d:a→1"},
		{name: "more than the window apart is a new row",
			recs:    []normalize.Record{recT("d:a2", "2026-11-14", "40", dr, "invoice")},
			entries: []db.LedgerEntry{entryOf(1, recT("d:a1", d1, "40", dr, "invoice"), StateWritten)},
			want:    "create:d:a2"},
		{name: "same id more than the window apart is still a change",
			recs:    []normalize.Record{recT("d:a", "2026-11-14", "40", dr, "invoice")},
			entries: []db.LedgerEntry{entryOf(1, recT("d:a", d1, "40", dr, "invoice"), StateWritten)},
			want:    "conflict:d:a→1"},
		{name: "same id with another amount is still a change",
			recs:    []normalize.Record{recT("d:a", d1, "41", dr, "invoice")},
			entries: []db.LedgerEntry{entryOf(1, recT("d:a", d1, "40", dr, "invoice"), StateWritten)},
			want:    "conflict:d:a→1"},
		{name: "two candidates on different days: held",
			recs: []normalize.Record{recT("d:x", d2, "3", dr, "coffee")},
			entries: []db.LedgerEntry{entryOf(1, recT("d:c1", d1, "3", dr, "coffee"), StateWritten),
				entryOf(2, recT("d:c2", "2026-11-12", "3", dr, "coffee"), StateWritten)},
			want: "conflict:d:x", targets: 2},
		{name: "identical rows moved together pair by count",
			recs: []normalize.Record{recT("d:x", d2, "3", dr, "coffee"), recT("d:x-2", d2, "3", dr, "coffee")},
			entries: []db.LedgerEntry{entryOf(1, recT("d:c", d1, "3", dr, "coffee"), StateWritten),
				entryOf(2, recT("d:c-2", d1, "3", dr, "coffee"), StateWritten)},
			want: "redate:d:x→1+d:x redate:d:x-2→2+d:x-2"},
		{name: "candidate outside the read: held",
			recs:    []normalize.Record{recT("d:a2", "2026-11-01", "40", dr, "invoice")},
			entries: []db.LedgerEntry{entryOf(1, recT("d:a1", "2026-10-31", "40", dr, "invoice"), StateWritten)},
			want:    "conflict:d:a2", targets: 1},
		{name: "another description is a new row",
			recs:    []normalize.Record{recT("d:a2", d2, "40", dr, "rent")},
			entries: []db.LedgerEntry{entryOf(1, recT("d:a1", d1, "40", dr, "invoice"), StateWritten)},
			want:    "create:d:a2"},
		{name: "no description on either side: held",
			recs:    []normalize.Record{recT("d:a2", d2, "40", dr, "")},
			entries: []db.LedgerEntry{entryOf(1, recT("d:a1", d1, "40", dr, ""), StateWritten)},
			want:    "conflict:d:a2", targets: 1},
		{name: "an open pending row could be it too: held, and the pending row kept",
			recs:    []normalize.Record{recT("d:a2", d2, "40", dr, "invoice")},
			entries: []db.LedgerEntry{entryOf(1, recT("d:a1", d1, "40", dr, "invoice"), StateWritten), pending},
			want:    "conflict:d:a2", targets: 1},
		{name: "a row deleted in Wealthfolio moves as an alias, never recreated",
			recs:    []normalize.Record{recT("d:a2", d2, "40", dr, "invoice")},
			entries: []db.LedgerEntry{entryOf(1, recT("d:a1", d1, "40", dr, "invoice"), StateDeletedInWF)},
			want:    "alias:d:a2→1+d:a2"},
		{name: "a rebuilt row nearby: held",
			recs:    []normalize.Record{recT("d:a2", d2, "40", dr, "invoice")},
			entries: []db.LedgerEntry{entry(1, "r:OLD:2026-11-10", B, StateWritten, d1, "40", "", 0, 0)},
			want:    "conflict:d:a2", targets: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := BuildPlan(input(slices.Clone(tc.recs), slices.Clone(tc.entries)))
			if got := summary(p); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			for _, a := range p.Actions {
				if a.Kind == ActConflict && a.Entry == nil && len(a.Targets) != tc.targets {
					t.Fatalf("targets %d, want %d", len(a.Targets), tc.targets)
				}
			}
		})
	}
}

// rebuilt is the record a ledger rebuilt from Wealthfolio holds: economics
// and counterparty, no description.
func rebuilt(id, date, amount, dir, cp string) normalize.Record {
	r := recT(id, date, amount, dir, "")
	r.Remittance, r.EntryReference, r.Derived, r.Rebuilt, r.CounterpartyNorm = nil, "", false, true, cp
	return r
}

// Rows rebuilt from Wealthfolio have no description: a row pairs with one
// by amount and day only when every unmatched row of that amount and day
// reads the same, and counterparties do not differ.
func TestPlanRebuiltPairing(t *testing.T) {
	t.Parallel()
	const d = "2026-11-10"
	dr := normalize.Debit
	cp := func(r normalize.Record, c string) normalize.Record { r.CounterpartyNorm = c; return r }
	cases := []struct {
		name    string
		recs    []normalize.Record
		entries []db.LedgerEntry
		want    string
	}{
		{name: "one row for one rebuilt entry",
			recs:    []normalize.Record{recT("d:a", d, "40", dr, "invoice")},
			entries: []db.LedgerEntry{entryOf(1, rebuilt("r:OLD:"+d, d, "40", dr, ""), StateWritten)},
			want:    "alias:d:a→1+d:a"},
		{name: "identical rows pair by count",
			recs:    []normalize.Record{recT("d:c", d, "3", dr, "coffee"), recT("d:c-2", d, "3", dr, "coffee")},
			entries: []db.LedgerEntry{entryOf(1, rebuilt("r:O1:"+d, d, "3", dr, ""), StateWritten), entryOf(2, rebuilt("r:O2:"+d, d, "3", dr, ""), StateWritten)},
			want:    "alias:d:c→1+d:c alias:d:c-2→2+d:c-2"},
		{name: "rows that read differently are held",
			recs:    []normalize.Record{recT("d:a", d, "3", dr, "coffee"), recT("d:b", d, "3", dr, "tea")},
			entries: []db.LedgerEntry{entryOf(1, rebuilt("r:O1:"+d, d, "3", dr, ""), StateWritten)},
			want:    "conflict:d:a conflict:d:b"},
		{name: "another counterparty is held",
			recs:    []normalize.Record{cp(recT("d:a", d, "40", dr, "invoice"), "shop b")},
			entries: []db.LedgerEntry{entryOf(1, rebuilt("r:OLD:"+d, d, "40", dr, "shop a"), StateWritten)},
			want:    "conflict:d:a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := summary(BuildPlan(input(slices.Clone(tc.recs), slices.Clone(tc.entries)))); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
