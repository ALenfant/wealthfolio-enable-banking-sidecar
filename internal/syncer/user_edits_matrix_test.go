package syncer

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfwrite"
)

// The tests in this file run on the simulated Wealthfolio in every run, and
// on a real one in contract runs (matrix_contract_test.go). They take the
// backend as a parameter and use only what both offer (wfServer).

// userEditKind is one kind of edit a user makes in Wealthfolio.
type userEditKind struct {
	name     string
	spending bool   // Spending covers the account, so the sidecar can see it
	field    string // the bank field the edit changes ("" for data outside the row)
	apply    func(f wfServer, id string)
	// kept reports whether the edit is still there.
	kept func(f wfServer, id string) bool
	// protects is whether the edit makes the activity the user's: then no
	// bank change reaches the fields the user owns.
	protects bool
	// fakeOnly, when set, says why the edit cannot be made on a real
	// Wealthfolio.
	fakeOnly string
}

var userEditKinds = []userEditKind{
	{name: "notes", field: "notes", protects: true,
		apply: func(f wfServer, id string) { f.UserEdit(id, wffake.Edit{Notes: wffake.S("mine")}) },
		kept:  func(f wfServer, id string) bool { return deref(f.Get(id).Comment) == "mine" }},
	{name: "date", field: "date", protects: true,
		apply: func(f wfServer, id string) { f.UserEdit(id, wffake.Edit{Date: wffake.S("2026-11-08")}) },
		kept:  func(f wfServer, id string) bool { return strings.HasPrefix(f.Get(id).Date, "2026-11-08") }},
	{name: "amount", field: "amount", protects: true,
		apply: func(f wfServer, id string) { f.UserEdit(id, wffake.Edit{Amount: wffake.S("99")}) },
		kept:  func(f wfServer, id string) bool { return amountIs(f.Get(id), "99") }},
	{name: "type", field: "type", protects: true,
		apply: func(f wfServer, id string) { f.UserEdit(id, wffake.Edit{Type: wffake.S(wf.TypeDeposit)}) },
		kept:  func(f wfServer, id string) bool { return f.Get(id).ActivityType == wf.TypeDeposit }},
	{name: "void", field: "status", protects: true,
		apply: func(f wfServer, id string) { f.UserEdit(id, wffake.Edit{Status: wffake.S(wf.StatusVoid)}) },
		kept:  func(f wfServer, id string) bool { return f.Get(id).Status == wf.StatusVoid }},
	{name: "needs review", protects: true,
		apply: func(f wfServer, id string) { b := true; f.UserEdit(id, wffake.Edit{NeedsReview: &b}) },
		kept:  func(f wfServer, id string) bool { return f.Raw(id)["needsReview"] == true }},
	{name: "manual category", spending: true, protects: true,
		apply: func(f wfServer, id string) {
			assignFitting(f, id, wf.SourceManual)
		},
		kept: func(f wfServer, id string) bool { return hasCategory(f, id, wf.SourceManual) }},
	{name: "imported category", spending: true, protects: true,
		fakeOnly: "Wealthfolio's API cannot set a category with the import source",
		apply: func(f wfServer, id string) {
			assignFitting(f, id, wf.SourceImport)
		},
		kept: func(f wfServer, id string) bool { return hasCategory(f, id, wf.SourceImport) }},
	{name: "rule category", spending: true, protects: false,
		apply: func(f wfServer, id string) {
			assignFitting(f, id, wf.SourceRule)
		},
		kept: func(f wfServer, id string) bool { return hasCategory(f, id, wf.SourceRule) }},
	{name: "split", spending: true, protects: true,
		apply: func(f wfServer, id string) { f.UserSplits(id) },
		kept:  func(f wfServer, id string) bool { return f.SplitCount(id) == 2 }},
	// Split while the account was in Spending, which it then left: the
	// split stays, but the sidecar cannot see it.
	{name: "split, Spending off", protects: false,
		apply: func(f wfServer, id string) {
			f.SetSpending(true, f.Get(id).AccountID)
			f.UserSplits(id)
			f.SetSpending(false)
		},
		kept: func(f wfServer, id string) bool {
			f.SetSpending(true, f.Get(id).AccountID)
			defer f.SetSpending(false)
			return f.SplitCount(id) == 2
		}},
	{name: "event tag", spending: true, protects: true,
		apply: func(f wfServer, id string) { f.UserEvent(id, "ev1") },
		kept:  func(f wfServer, id string) bool { return f.Event(id) == "ev1" }},
	{name: "field of a newer Wealthfolio", protects: false,
		fakeOnly: "needs a Wealthfolio version that adds a field",
		apply:    func(f wfServer, id string) { f.(*wffake.Server).ExtraField(id, "newField", "v") },
		kept:     func(f wfServer, id string) bool { return f.Raw(id)["newField"] == "v" }},
}

// skipOn skips an edit kind the backend cannot make.
func (ek userEditKind) skipOn(t *testing.T, b wfBackend) {
	if b.real && ek.fakeOnly != "" {
		t.Skip(ek.fakeOnly)
	}
}

// assignFitting sets a category of the taxonomy that fits the activity's
// type, as Wealthfolio requires: income for money in, spending for money out.
func assignFitting(f wfServer, id, source string) {
	switch f.Get(id).ActivityType {
	case wf.TypeDeposit, wf.TypeCredit, wf.TypeTransferIn:
		f.UserAssign(id, "income_sources", "cat_income_other", source)
	default:
		f.UserAssign(id, "spending_categories", "cat_food", source)
	}
}

func hasCategory(f wfServer, id, source string) bool {
	for _, a := range f.Assignments(id) {
		if a.Source == source {
			return true
		}
	}
	return false
}

// amountIs compares an activity's amount as a decimal: a real Wealthfolio
// may write 12 as 12.00.
func amountIs(a wf.ActivityDetails, want string) bool {
	got, err := decimal.NewFromString(deref(a.Amount))
	return err == nil && got.Equal(decimal.RequireFromString(want))
}

// trigger is a sync event that writes an imported activity.
type trigger struct {
	name string
	// setup imports the activity (the first of bank account 1) and returns
	// the harness.
	setup func(t *testing.T, b wfBackend) *harness
	// fire makes the bank change the activity and syncs; it returns the
	// error of an Issues action, if the trigger is one.
	fire func(t *testing.T, h *harness) error
	// bank reports whether the bank's change reached the activity.
	bank func(a wf.ActivityDetails) bool
	// userChoice lists the fields the trigger replaces because the user
	// chose the bank's version.
	userChoice []string
	// changesAmount is whether the bank's change is a new amount, which
	// would delete the activity's splits.
	changesAmount bool
	// voids is whether the bank's change is a VOID status.
	voids bool
}

var triggers = []trigger{
	{name: "booking",
		setup: pendingImportedOn,
		fire: func(t *testing.T, h *harness) error {
			*h.now = h.now.Add(48 * time.Hour)
			h.bank.pages = [][]eb.Transaction{{btxCP("ER-1", "2026-11-17", "-50", "Hotel")}}
			h.run(t, attended)
			return nil
		},
		bank: func(a wf.ActivityDetails) bool { return strings.HasPrefix(a.Date, "2026-11-17") }},
	{name: "pending update",
		setup: pendingImportedOn,
		fire: func(t *testing.T, h *harness) error {
			*h.now = h.now.Add(24 * time.Hour)
			h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-15", "-55", "Hotel")}}
			h.run(t, attended)
			return nil
		},
		bank:          func(a wf.ActivityDetails) bool { return amountIs(a, "55") },
		changesAmount: true},
	{name: "redate",
		setup: changedRowOn,
		fire: func(t *testing.T, h *harness) error {
			*h.now = h.now.Add(12 * time.Hour)
			h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-11", "-12", "DBIT", "subscription")}}
			h.run(t, scheduled)
			return nil
		},
		bank: func(a wf.ActivityDetails) bool { return strings.HasPrefix(a.Date, "2026-11-11") }},
	{name: "Issues: use the bank's version",
		setup: changedRowOn,
		fire: func(t *testing.T, h *harness) error {
			en := changeAtBank(t, h)
			return h.e.Resolve(h.ctx, en, ResolveAccept, 0)
		},
		bank:          func(a wf.ActivityDetails) bool { return amountIs(a, "13") },
		userChoice:    []string{"amount", "date", "status"},
		changesAmount: true},
	{name: "vanished pending",
		setup: pendingImportedOn,
		fire:  func(t *testing.T, h *harness) error { vanish(t, h); return nil },
		bank:  func(a wf.ActivityDetails) bool { return a.Status == wf.StatusVoid },
		voids: true},
	{name: "Issues: void",
		setup: pendingImportedOn,
		fire: func(t *testing.T, h *harness) error {
			vanish(t, h)
			en := entryForActivity(t, h, h.first(t, 1))
			if en.KeptAt == nil {
				return nil // voided by the bank already
			}
			return h.e.Resolve(h.ctx, en.ID, ResolveVoidPending, 0)
		},
		bank:       func(a wf.ActivityDetails) bool { return a.Status == wf.StatusVoid },
		userChoice: []string{"status"},
		voids:      true},
}

// pendingImportedOn imports one pending transaction.
func pendingImportedOn(t *testing.T, b wfBackend) *harness {
	h := pendingHarnessOn(t, b)
	h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-15", "-50", "Hotel")}}
	h.run(t, attended)
	return h
}

// changedRowOn imports one booked transaction.
func changedRowOn(t *testing.T, b wfBackend) *harness {
	h := setupOn(t, b, "CASH", "", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "-12", "DBIT", "subscription")}}
	h.run(t, attended)
	return h
}

// changeAtBank has the bank change the booked row's amount, which holds it
// as a changed row in Issues.
func changeAtBank(t *testing.T, h *harness) int64 {
	*h.now = h.now.Add(12 * time.Hour)
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "-13", "DBIT", "subscription")}}
	h.run(t, scheduled)
	return onlyChanged(t, h)
}

// vanish syncs until the bank's absence of a pending row voids it.
func vanish(t *testing.T, h *harness) {
	h.bank.pages = [][]eb.Transaction{{}}
	*h.now = h.now.Add(24 * time.Hour)
	h.run(t, attended)
	*h.now = h.now.Add(10 * 24 * time.Hour)
	h.run(t, attended)
}

func entryForActivity(t *testing.T, h *harness, activityID string) db.LedgerEntry {
	t.Helper()
	es, err := h.e.Store.Q.ListLedgerEntries(h.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if e.WfActivityID != nil && *e.WfActivityID == activityID {
			return e
		}
	}
	t.Fatalf("no entry for %s", activityID)
	return db.LedgerEntry{}
}

func onlyChanged(t *testing.T, h *harness) int64 {
	t.Helper()
	es, err := h.e.Store.Q.ListLedgerEntries(h.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if e.State == StateConflict && e.WfActivityID != nil {
			return e.ID
		}
	}
	t.Fatal("no changed entry")
	return 0
}

func TestUserEditsMatrix(t *testing.T) { userEditsMatrix(t, simulated) }

// Every kind of user edit, under every write trigger: what the user set
// stays, unless they chose the bank's version of that field; the bank's
// change reaches only activities the user has not made theirs; three more
// syncs change nothing; and no write went beyond what it was permitted.
func userEditsMatrix(t *testing.T, b wfBackend) {
	b.parallel(t)
	for _, tr := range triggers {
		for _, ek := range userEditKinds {
			t.Run(tr.name+"/"+ek.name, func(t *testing.T) {
				b.parallel(t)
				ek.skipOn(t, b)
				h := tr.setup(t, b)
				id := h.first(t, 1)
				if ek.spending {
					h.srv.SetSpending(true, h.cash)
				}
				ek.apply(h.srv, id)
				err := tr.fire(t, h)
				chosen := ek.field != "" && contains(tr.userChoice, ek.field)

				splits := strings.HasPrefix(ek.name, "split")
				// The bank reaches the activity unless the user made it theirs
				// (and did not choose the bank's version), and never by deleting
				// splits without the user's confirmation.
				wantReach := (!ek.protects || tr.userChoice != nil) && !(splits && tr.changesAmount)
				switch {
				case splits && tr.userChoice != nil && tr.changesAmount:
					if err == nil {
						t.Fatal("the bank's amount was written over the splits")
					}
				case err != nil:
					t.Fatalf("Issues action: %v", err)
				}
				if !chosen && !ek.kept(h.srv, id) {
					t.Fatalf("the user's %s was lost: %+v", ek.name, h.srv.Raw(id))
				}
				// A VOID the user set looks the same as the bank's.
				if reached := tr.bank(h.srv.Get(id)); reached != wantReach && !(tr.voids && ek.name == "void") {
					t.Fatalf("bank change reached: %v, want %v (%+v)", reached, wantReach, h.srv.Raw(id))
				}

				writes := h.writes(t)
				var updates int
				if h.wf != nil {
					updates = h.wf.Updates
				}
				for range 3 {
					*h.now = h.now.Add(6 * time.Hour)
					h.run(t, scheduled)
				}
				if !chosen && !ek.kept(h.srv, id) {
					t.Fatalf("lost after more syncs: %+v", h.srv.Raw(id))
				}
				if ek.protects && h.writes(t) != writes {
					t.Fatalf("%d more writes to an activity the user made theirs", h.writes(t)-writes)
				}
				if ek.protects && h.wf != nil && h.wf.Updates != updates {
					t.Fatalf("%d more updates reached the server", h.wf.Updates-updates)
				}
				var bad int
				if err := h.e.Store.DB.QueryRow(`SELECT COUNT(*) FROM wf_write_journal WHERE outcome = 'post_violation'`).Scan(&bad); err != nil || bad > 0 {
					t.Fatalf("writes beyond what was permitted: %d (%v)", bad, err)
				}
			})
		}
	}
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func TestIssuesVoidKeepsTheRowTheUsers(t *testing.T) { issuesVoidKeepsTheRowTheUsers(t, simulated) }

// An Issues void of a row the user edited keeps the row theirs: the void
// is not taken for a proof that the row is the sidecar's, so later writes
// (undo, transfers) still leave it alone.
func issuesVoidKeepsTheRowTheUsers(t *testing.T, b wfBackend) {
	b.parallel(t)
	h := pendingImportedOn(t, b)
	id := h.first(t, 1)
	h.srv.UserEdit(id, wffake.Edit{Notes: wffake.S("mine")})
	vanish(t, h)
	en := entryForActivity(t, h, id)
	if en.KeptAt == nil {
		t.Fatal("not kept")
	}
	if err := h.e.Resolve(h.ctx, en.ID, ResolveVoidPending, 0); err != nil || h.srv.Get(id).Status != wf.StatusVoid {
		t.Fatalf("void: %v %+v", err, h.srv.Get(id))
	}
	if touched, reasons, err := h.e.W.Touched(h.ctx, id); err != nil || !touched {
		t.Fatalf("no longer the user's: %v %v", reasons, err)
	}
}

func TestLostHistoryKeepsEdits(t *testing.T) { lostHistoryKeepsEdits(t, simulated) }

// Re-imported or rebuilt after the sidecar forgot its history or lost its
// database, the activities the user touched stay theirs; the others follow
// the bank.
func lostHistoryKeepsEdits(t *testing.T, b wfBackend) {
	b.parallel(t)
	for _, c := range []struct{ lost, recover string }{{"history forgotten", "re-import"}, {"database lost", "re-import"},
		{"history forgotten", "rebuild"}, {"database lost", "rebuild"}} {
		lost := c.lost
		t.Run(c.lost+", "+c.recover, func(t *testing.T) {
			b.parallel(t)
			h := pendingHarnessOn(t, b)
			h.srv.SetSpending(true, h.cash)
			h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-15", "-50", "Hotel"), ptx("P2", "2026-11-15", "-20", "Cafe"),
				ptx("P3", "2026-11-15", "-30", "Shop")}}
			h.run(t, attended)
			ids := h.activities(t, 1)
			if len(ids) != 3 {
				t.Fatalf("imported %v", ids)
			}
			edited, untouched, categorised := ids[0], ids[1], ids[2]
			h.srv.UserEdit(edited, wffake.Edit{Notes: wffake.S("mine")})
			h.srv.UserAssign(categorised, "spending_categories", "cat_food", wf.SourceManual)
			tables := []string{"issues", "ledger_aliases", "ledger_entries"}
			if lost == "database lost" {
				tables = append(tables, "wf_write_journal", "wf_activity_state")
			}
			for _, tb := range tables {
				if _, err := h.e.Store.DB.Exec(`DELETE FROM ` + tb); err != nil {
					t.Fatal(err)
				}
			}
			*h.now = h.now.Add(time.Hour)
			if c.recover == "rebuild" {
				if res, err := h.e.RebuildLedger(h.ctx, 1); err != nil || res.Added != 3 {
					t.Fatalf("rebuild: %+v %v", res, err)
				}
			} else if ar := h.run(t, attended); ar.Confirmed != 3 || ar.Created != 0 {
				t.Fatalf("re-import: %+v", ar)
			}
			*h.now = h.now.Add(48 * time.Hour)
			h.bank.pages = [][]eb.Transaction{{btxCP("ER-1", "2026-11-17", "-50", "Hotel"), btxCP("ER-2", "2026-11-17", "-20", "Cafe"),
				btxCP("ER-3", "2026-11-17", "-30", "Shop")}}
			h.run(t, attended)

			// Without its database the sidecar cannot prove the status is its
			// own, so a row the user touched keeps it too.
			wantStatus := wf.StatusPosted
			if lost == "database lost" {
				wantStatus = wf.StatusPending
			}
			for _, id := range []string{edited, categorised} {
				a := h.srv.Get(id)
				if !strings.HasPrefix(a.Date, "2026-11-15") || a.Status != wantStatus {
					t.Errorf("%s: the bank's change reached a row the user touched: %+v", id, a)
				}
			}
			if deref(h.srv.Get(edited).Comment) != "mine" || !hasCategory(h.srv, categorised, wf.SourceManual) {
				t.Errorf("the user's edits were lost: %+v %+v", h.srv.Get(edited), h.srv.Assignments(categorised))
			}
			if a := h.srv.Get(untouched); !strings.HasPrefix(a.Date, "2026-11-17") || a.Status != wf.StatusPosted {
				t.Errorf("an untouched row did not follow the bank: %+v", a)
			}
		})
	}
}

// A create whose response was lost is proven the sidecar's on the next run,
// unless the user changed it meanwhile. (Simulated only: a real server
// cannot lose a response on demand.)
func TestLostCreateResponse(t *testing.T) {
	t.Parallel()
	for _, edited := range []bool{false, true} {
		t.Run(map[bool]string{false: "untouched", true: "edited meanwhile"}[edited], func(t *testing.T) {
			h := pendingHarness(t)
			h.wf.Mu.Lock()
			h.wf.DropNextResponse = true
			h.wf.Mu.Unlock()
			h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-15", "-50", "Hotel")}}
			if ar := h.run(t, attended); ar.WriteFailed != 1 || h.wf.Len() != 1 {
				t.Fatalf("first run: %+v", ar)
			}
			if edited {
				userEdit(h.wf, "act1", "mine")
			}
			*h.now = h.now.Add(time.Hour)
			if ar := h.run(t, attended); ar.Confirmed != 1 {
				t.Fatalf("second run: %+v", ar)
			}
			*h.now = h.now.Add(48 * time.Hour)
			h.bank.pages = [][]eb.Transaction{{btxCP("ER-1", "2026-11-17", "-50", "Hotel")}}
			h.run(t, attended)
			a := h.wf.Get("act1")
			if moved := strings.HasPrefix(a.Date, "2026-11-17"); moved == edited {
				t.Fatalf("booked row moved: %v, edited: %v (%+v)", moved, edited, a)
			}
			if edited && deref(a.Comment) != "mine" {
				t.Fatalf("notes lost: %+v", a)
			}
		})
	}
}

func TestTransferConversionMatrix(t *testing.T) { transferConversionMatrix(t, simulated) }

// Every kind of user edit, on either side, before an own-account transfer is
// converted: a side the user made theirs is never converted, which would
// retype it and clear its categories.
func transferConversionMatrix(t *testing.T, b wfBackend) {
	b.parallel(t)
	out := btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint")
	in := btx("I1", "2026-11-14", "40", "CRDT", "VIR from main")
	for _, side := range []string{"withdrawal", "deposit"} {
		for _, ek := range userEditKinds {
			t.Run(side+"/"+ek.name, func(t *testing.T) {
				b.parallel(t)
				ek.skipOn(t, b)
				h, id1, id2 := transferHarnessOn(t, b)
				// The edited side is imported first; the other side's import
				// then finds the pair and tries to convert it.
				first, second := id1, id2
				firstTx, secondTx := out, in
				if side == "deposit" {
					first, second, firstTx, secondTx = id2, id1, in, out
				}
				h.runOnly(t, first, firstTx)
				id := h.first(t, first)
				apply, kept := ek.apply, ek.kept
				if ek.name == "type" && side == "deposit" {
					apply = func(f wfServer, id string) { f.UserEdit(id, wffake.Edit{Type: wffake.S(wf.TypeWithdrawal)}) }
					kept = func(f wfServer, id string) bool { return f.Get(id).ActivityType == wf.TypeWithdrawal }
				}
				apply(h.srv, id)
				h.runOnly(t, second, secondTx)
				converted := isTransfer(h.srv.Get(h.first(t, second)))
				// A split left from a time in Spending cannot be seen, but the
				// conversion's review refuses to remove it.
				if want := !ek.protects && ek.name != "split, Spending off"; converted != want {
					t.Fatalf("converted: %v, want %v", converted, want)
				}
				// A conversion clears a rule's category, which is not the user's.
				if !(converted && ek.name == "rule category") && !kept(h.srv, id) {
					t.Fatalf("the user's %s was lost: %+v", ek.name, h.srv.Raw(id))
				}
			})
		}
	}
}

func TestAlreadyLinkedPairIsAdopted(t *testing.T) { alreadyLinkedPairIsAdopted(t, simulated) }

// A pair found linked already is recorded as is: the user's link keeps both
// sides theirs; the sidecar's own, unrecorded conversion keeps them its own.
func alreadyLinkedPairIsAdopted(t *testing.T, b wfBackend) {
	b.parallel(t)
	for _, by := range []string{"the user", "the sidecar"} {
		t.Run(by, func(t *testing.T) {
			b.parallel(t)
			h, id1, id2 := transferHarnessOn(t, b)
			tu := h.e.TuningNow()
			tu.TransfersLink = false
			h.e.SetTuning(tu)
			h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
			h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
			outID, inID := h.first(t, id1), h.first(t, id2)
			if by == "the user" {
				h.srv.UserLink(outID, inID)
			} else if res, err := h.e.W.ConvertTransfer(h.ctx, outID, inID, h.cash, h.cash2); err != nil || res.Outcome != wfwrite.Written {
				t.Fatalf("%+v %v", res, err)
			}
			tu.TransfersLink = true
			h.e.SetTuning(tu)
			rep := h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
			if transfersOf(rep).Linked != 1 {
				t.Fatalf("not recorded: %+v", rep.Transfers)
			}
			for _, id := range []string{outID, inID} {
				if touched, _, err := h.e.W.Touched(h.ctx, id); err != nil || touched != (by == "the user") {
					t.Errorf("%s touched: %v (%v)", id, touched, err)
				}
			}
		})
	}
}

func TestAcceptOverSplitsNeedsConfirmation(t *testing.T) {
	acceptOverSplitsNeedsConfirmation(t, simulated)
}

// "Use the bank's version" over splits needs the user's confirmation.
func acceptOverSplitsNeedsConfirmation(t *testing.T, b wfBackend) {
	b.parallel(t)
	h := changedRowOn(t, b)
	id := h.first(t, 1)
	h.srv.SetSpending(true, h.cash)
	h.srv.UserSplits(id)
	en := changeAtBank(t, h)
	if err := h.e.Resolve(h.ctx, en, ResolveAccept, 0); err == nil || h.srv.SplitCount(id) != 2 || !amountIs(h.srv.Get(id), "12") {
		t.Fatalf("accepted over the splits: %v", err)
	}
	if issues := openIssues(t, h, IssueWriteRefused); len(issues) != 1 {
		t.Fatalf("confirmation issues: %d", len(issues))
	}
	if err := h.e.Resolve(h.ctx, en, ResolveAcceptRemoveSplits, 0); err != nil {
		t.Fatal(err)
	}
	if h.srv.SplitCount(id) != 0 || !amountIs(h.srv.Get(id), "13") || len(openIssues(t, h, IssueWriteRefused)) != 0 {
		t.Fatalf("after confirmation: splits %d %+v", h.srv.SplitCount(id), h.srv.Get(id))
	}
}

func TestKeepThenBankMoveKeepsTheRow(t *testing.T) { keepThenBankMoveKeepsTheRow(t, simulated) }

// After "keep mine" in Issues, a date change of the same transaction made
// by the bank does not write the bank's amount over the kept one.
func keepThenBankMoveKeepsTheRow(t *testing.T, b wfBackend) {
	b.parallel(t)
	h := changedRowOn(t, b)
	id := h.first(t, 1)
	en := changeAtBank(t, h)
	if err := h.e.Resolve(h.ctx, en, ResolveKeep, 0); err != nil {
		t.Fatal(err)
	}
	*h.now = h.now.Add(12 * time.Hour)
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-11", "-13", "DBIT", "subscription")}}
	h.run(t, scheduled)
	if a := h.srv.Get(id); !amountIs(a, "12") || !strings.HasPrefix(a.Date, "2026-11-10") {
		t.Fatalf("the kept activity was rewritten: %+v", a)
	}
}

func TestUndoKeepsWhatMayBeTheUsers(t *testing.T) { undoKeepsWhatMayBeTheUsers(t, simulated) }

// Undo deletes only what is provably the sidecar's, re-reading each row
// right before deleting it; -include-edited lifts all but the linked rows.
func undoKeepsWhatMayBeTheUsers(t *testing.T, b wfBackend) {
	b.parallel(t)
	for _, ek := range userEditKinds {
		for _, include := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/include edited %v", ek.name, include), func(t *testing.T) {
				b.parallel(t)
				ek.skipOn(t, b)
				h := setupOn(t, b, "CASH", "", "EUR")
				if ek.spending || ek.name == "notes" {
					h.srv.SetSpending(true, h.cash)
				}
				h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "-12", "DBIT", "subscription")}}
				h.run(t, attended)
				id := h.first(t, 1)
				ek.apply(h.srv, id)
				res, err := h.e.Undo(h.ctx, 1, true, include)
				if err != nil {
					t.Fatal(err)
				}
				// Outside Spending there is nothing outside the rows to see: a
				// split left from a time the account was in Spending is
				// deleted with the row (DESIGN.md §19).
				deleted := !h.srv.Has(id)
				want := include || !ek.protects
				if deleted != want {
					t.Fatalf("deleted: %v, want %v (%+v)", deleted, want, res)
				}
			})
		}
	}
}

func TestUndoKeepsLinkedRows(t *testing.T) { undoKeepsLinkedRows(t, simulated) }

// Undo never deletes a linked transfer, which would take the other side too.
func undoKeepsLinkedRows(t *testing.T, b wfBackend) {
	b.parallel(t)
	h, id1, id2 := transferHarnessOn(t, b)
	h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
	h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	outID, inID := h.first(t, id1), h.first(t, id2)
	if !isTransfer(h.srv.Get(outID)) {
		t.Fatal("not linked")
	}
	if res, err := h.e.Undo(h.ctx, id1, true, true); err != nil || res.KeptLinked != 1 || !h.srv.Has(outID) || !h.srv.Has(inID) {
		t.Fatalf("undo %+v %v", res, err)
	}
}

// An edit made between undo's check and its delete is caught by the re-read
// right before the delete. (Simulated only: the edit must land at that
// exact moment.)
func TestUndoRereadsBeforeEachDelete(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.wf.SetSpending(true, "wf-cash")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "-12", "DBIT", "a"), btx("E2", "2026-11-11", "-3", "DBIT", "b")}}
	h.run(t, attended)
	dry, err := h.e.Undo(h.ctx, 1, false, false)
	if err != nil || dry.Delete != 2 {
		t.Fatalf("dry run %+v %v", dry, err)
	}
	h.wf.Mu.Lock()
	h.wf.BeforeApply = func(op string, ids []string) {
		h.wf.BeforeApply = nil
		userEdit(h.wf, "act2", "mine") // while the first delete is sent
	}
	h.wf.Mu.Unlock()
	res, err := h.e.Undo(h.ctx, 1, true, false)
	if err != nil || res.Deleted != 1 || res.KeptEdited != 1 || !h.wf.Has("act2") {
		t.Fatalf("undo %+v %v", res, err)
	}
}

func TestEditedOpeningSurvivesRepeatedUndo(t *testing.T) {
	editedOpeningSurvivesRepeatedUndo(t, simulated)
}

// An opening balance the user edited survives one undo after another.
func editedOpeningSurvivesRepeatedUndo(t *testing.T, b wfBackend) {
	b.parallel(t)
	h := openingSetupOn(t, b)
	h.srv.SetSpending(true, h.cash)
	importWithOpening(t, h, nil)
	rows := openingRows(h)
	if len(rows) != 1 {
		t.Fatal("no opening")
	}
	h.srv.UserEdit(rows[0].ID, wffake.Edit{Notes: wffake.S("my opening")})
	for i := range 2 {
		if _, err := h.e.Undo(h.ctx, 1, true, false); err != nil {
			t.Fatal(err)
		}
		if !h.srv.Has(rows[0].ID) {
			t.Fatalf("undo %d deleted the edited opening", i+1)
		}
	}
}
