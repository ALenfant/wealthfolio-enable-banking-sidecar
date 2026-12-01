package wfwrite

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
)

var ctx = context.Background()

// bankRow creates an activity as the sidecar does and returns its id.
func (r *rig) bankRow(t *testing.T, key, account, typ, status, day, amount, notes string) string {
	t.Helper()
	a, err := r.w.Create(ctx, CreateFromBank, wf.NewActivity{AccountID: account, ActivityType: typ, ActivityDate: day,
		Amount: amount, Currency: "EUR", Status: status, Notes: &notes, SourceSystem: "ENABLE_BANKING",
		SourceRecordID: key, IdempotencyKey: key, Metadata: `{"enableBanking":{"v":1,"recordId":"` + key + `"}}`})
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

func dec(s string) *decimal.Decimal { d := decimal.RequireFromString(s); return &d }
func str(s string) *string          { return &s }

// lastBody returns the body of the last write the fake received.
func (r *rig) lastBody(t *testing.T) map[string]any {
	t.Helper()
	ms := r.f.Mutations()
	var b map[string]any
	if err := json.Unmarshal(ms[len(ms)-1].Body, &b); err != nil {
		t.Fatal(err)
	}
	return b
}

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (r *rig) update(t *testing.T, in Intent, id string, tg Target, opt Options) Result {
	t.Helper()
	res, err := r.w.Update(ctx, in, id, tg, opt)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// An update sends the required fields and the notes, plus what it changes;
// everything else, a field the sidecar does not know included, is kept.
func TestUpdateIsMinimal(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
	r.f.ExtraField(id, "futureField", "kept")
	res := r.update(t, BookPending, id, Target{Notes: str("Shop"), Day: "2026-11-10", Amount: dec("10.00"), Type: wf.TypeWithdrawal,
		Status: wf.StatusPosted, EnableBanking: map[string]any{"v": 1, "recordId": "K1"}}, Options{})
	if res.Outcome != Written || res.Touched {
		t.Fatalf("result %+v", res)
	}
	body := r.lastBody(t)
	if got := keys(body); !slices.Equal(got, []string{"accountId", "activityDate", "activityType", "currency", "id", "metadata", "notes", "splitReview", "status"}) {
		t.Fatalf("sent %v", got)
	}
	raw := r.f.Raw(id)
	if raw["futureField"] != "kept" || raw["status"] != wf.StatusPosted || raw["comment"] != "Shop" || body["activityDate"] != raw["date"] {
		t.Fatalf("row %v", raw)
	}
	if got := r.journal(t); got[len(got)-1] != "book_pending:ok" {
		t.Fatalf("journal %v", got)
	}
	if touched, _, _ := r.w.Touched(ctx, id); touched {
		t.Fatal("our own write made the row touched")
	}
	// Nothing left to change: nothing is sent.
	n := len(r.f.Mutations())
	if res := r.update(t, BookPending, id, Target{Notes: str("Shop"), Amount: dec("10"), Status: wf.StatusPosted,
		EnableBanking: map[string]any{"v": 1, "recordId": "K1"}}, Options{}); res.Outcome != Unchanged || len(r.f.Mutations()) != n {
		t.Fatalf("no-op wrote: %+v", res)
	}
}

// On a row the user edited, the bank only books it: the user's notes, date
// and amount stay, and what was not applied is reported.
func TestTouchedRowGetsStatusOnly(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
	r.f.UserEdit(id, wffake.Edit{Notes: wffake.S("mine")})
	res := r.update(t, BookPending, id, Target{Notes: str("Shop booked"), Day: "2026-11-11", Amount: dec("12"),
		Status: wf.StatusPosted}, Options{})
	if res.Outcome != Written || !res.Touched || !slices.Equal(res.Dropped, []Field{Amount, Date, Notes}) {
		t.Fatalf("result %+v", res)
	}
	a := r.f.Get(id)
	if *a.Comment != "mine" || *a.Amount != "10" || a.Status != wf.StatusPosted || !strings.HasPrefix(a.Date, "2026-11-10") {
		t.Fatalf("row %+v", a)
	}
	if _, sent := r.lastBody(t)["amount"]; sent {
		t.Fatal("amount sent")
	}
}

// Rule S: a status the user set is kept; only the sidecar's own last status
// moves.
func TestRuleS(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
	r.f.UserEdit(id, wffake.Edit{Status: wffake.S(wf.StatusVoid)})
	if res := r.update(t, BookPending, id, Target{Status: wf.StatusPosted}, Options{}); res.Outcome != Unchanged || !res.StatusKept {
		t.Fatalf("result %+v", res)
	}
	if r.f.Get(id).Status != wf.StatusVoid {
		t.Fatal("the user's VOID was revived")
	}
	// A VOID the sidecar wrote on an untouched row can be revived even after
	// the user touches the row.
	id2 := r.bankRow(t, "K2", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Cafe")
	if res := r.update(t, VoidFromBank, id2, Target{Status: wf.StatusVoid}, Options{}); res.Outcome != Written {
		t.Fatalf("void %+v", res)
	}
	r.f.UserEdit(id2, wffake.Edit{Notes: wffake.S("mine")})
	if res := r.update(t, VoidFromBank, id2, Target{Status: wf.StatusVoid}, Options{}); res.Outcome != Unchanged {
		t.Fatalf("void again %+v", res)
	}
	if res := r.update(t, UpdatePending, id2, Target{Status: wf.StatusPending, Amount: dec("11")}, Options{}); res.Outcome != Written ||
		r.f.Get(id2).Status != wf.StatusPending || *r.f.Get(id2).Amount != "10" || *r.f.Get(id2).Comment != "mine" {
		t.Fatalf("revive %+v %+v", res, r.f.Get(id2))
	}
	// Never to VOID from the bank on a touched row.
	if res := r.update(t, VoidFromBank, id2, Target{Status: wf.StatusVoid}, Options{}); res.Outcome != Unchanged || r.f.Get(id2).Status != wf.StatusPending {
		t.Fatalf("voided a touched row: %+v", res)
	}
}

// An edit at the same instant as our write is still seen, from the content.
func TestSameInstantEditIsSeen(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
	r.update(t, UpdatePending, id, Target{Notes: str("Shop 2")}, Options{})
	r.f.CollideNext()
	r.f.UserEdit(id, wffake.Edit{Notes: wffake.S("mine")})
	if touched, reasons, _ := r.w.Touched(ctx, id); !touched || !strings.Contains(reasons[0], "content") {
		t.Fatalf("touched %v %v", touched, reasons)
	}
}

// Categories, splits and event tags change no timestamp but are the user's;
// a rule's category is not.
func TestOutOfRowEdits(t *testing.T) {
	r := newRig(t)
	r.f.SetSpending(true, "wf-cash")
	mk := func(key string) string {
		return r.bankRow(t, key, "wf-cash", wf.TypeWithdrawal, wf.StatusPosted, "2026-11-10", "10", "Shop")
	}
	rule, manual, imported, split, event := mk("R"), mk("M"), mk("I"), mk("S"), mk("E")
	r.f.UserAssign(rule, "spending_categories", "cat_food", wf.SourceRule)
	r.f.UserAssign(manual, "spending_categories", "cat_food", wf.SourceManual)
	r.f.UserAssign(imported, "spending_categories", "cat_food", wf.SourceImport)
	r.f.UserSplits(split)
	r.f.UserEvent(event, "ev1")
	for id, want := range map[string]bool{rule: false, manual: true, imported: true, split: true, event: true} {
		if touched, reasons, err := r.w.Touched(ctx, id); err != nil || touched != want {
			t.Errorf("%s: touched %v %v %v", id, touched, reasons, err)
		}
	}
}

// The write is conditional: an edit between our review and our write makes
// Wealthfolio refuse it.
func TestEditDuringTheWriteIsRefused(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
	r.f.BeforeApply = func(op string, ids []string) {
		r.f.BeforeApply = nil
		r.f.UserEdit(id, wffake.Edit{Notes: wffake.S("mine")})
	}
	if res := r.update(t, UpdatePending, id, Target{Notes: str("Shop 2"), Amount: dec("11")}, Options{}); res.Outcome != Conflict {
		t.Fatalf("result %+v", res)
	}
	if a := r.f.Get(id); *a.Comment != "mine" || *a.Amount != "10" {
		t.Fatalf("row %+v", a)
	}
	if got := r.journal(t); got[len(got)-1] != "update_pending:cas_conflict" {
		t.Fatalf("journal %v", got)
	}
}

// Deleting splits needs the user's confirmation, even when Spending cannot
// show them.
func TestSplitRemovalNeedsConfirmation(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPosted, "2026-11-10", "10", "Shop")
	r.f.UserSplits(id) // Spending is off: the sidecar cannot see them
	if res := r.update(t, MoveDate, id, Target{Amount: dec("11")}, Options{}); res.Outcome != Refused {
		t.Fatalf("result %+v", res)
	}
	if r.f.SplitCount(id) != 2 {
		t.Fatal("splits removed")
	}
	if res := r.update(t, UserBankFigures, id, Target{Amount: dec("11")}, Options{RemoveSplits: true}); res.Outcome != Written || r.f.SplitCount(id) != 0 {
		t.Fatalf("confirmed removal %+v", res)
	}
}

// A write whose response is lost is proven ours by its operation id.
func TestLostResponseProvenByOperationID(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
	r.f.Mu.Lock()
	r.f.DropNextResponse = true
	r.f.Mu.Unlock()
	if res := r.update(t, BookPending, id, Target{Status: wf.StatusPosted}, Options{}); res.Outcome != Failed {
		t.Fatalf("result %+v", res)
	}
	if got := r.journal(t); got[len(got)-1] != "book_pending:in_flight" {
		t.Fatalf("journal %v", got)
	}
	if touched, reasons, _ := r.w.Touched(ctx, id); touched {
		t.Fatalf("our applied write made the row touched: %v", reasons)
	}
	if got := r.journal(t); got[len(got)-1] != "book_pending:ok" {
		t.Fatalf("journal %v", got)
	}
}

// A request lost before Wealthfolio applied it leaves the row as it was.
func TestLostRequestNotApplied(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
	r.f.Mu.Lock()
	r.f.DropNextRequest = true
	r.f.Mu.Unlock()
	r.update(t, BookPending, id, Target{Status: wf.StatusPosted}, Options{})
	if touched, reasons, _ := r.w.Touched(ctx, id); touched {
		t.Fatalf("touched: %v", reasons)
	}
	if got := r.journal(t); got[len(got)-1] != "book_pending:failed" {
		t.Fatalf("journal %v", got)
	}
	if res := r.update(t, BookPending, id, Target{Status: wf.StatusPosted}, Options{}); res.Outcome != Written {
		t.Fatalf("retry %+v", res)
	}
}

// A lost response followed by a user edit cannot be proven ours: the row is
// the user's for good.
func TestLostResponseThenUserEdit(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
	r.f.Mu.Lock()
	r.f.DropNextResponse = true
	r.f.Mu.Unlock()
	r.update(t, UpdatePending, id, Target{Notes: str("Shop 2")}, Options{})
	r.f.UserEdit(id, wffake.Edit{Notes: wffake.S("mine")})
	if touched, _, _ := r.w.Touched(ctx, id); !touched {
		t.Fatal("not touched")
	}
	if res := r.update(t, UpdatePending, id, Target{Notes: str("Shop 3")}, Options{}); res.Outcome != Unchanged || *r.f.Get(id).Comment != "mine" {
		t.Fatalf("result %+v", res)
	}
}

// A server that changes more than asked is caught, and the row is no longer
// written by the bank.
func TestPostWriteCheck(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
	r.f.AfterApply = func(op string, ids []string) {
		r.f.ModifyLocked(id, func(a *wffake.Activity) { a.Extra = map[string]any{"futureField": "surprise"} })
	}
	res := r.update(t, BookPending, id, Target{Status: wf.StatusPosted}, Options{})
	r.f.AfterApply = nil
	if res.Outcome != Written || !res.Touched {
		t.Fatalf("result %+v", res)
	}
	if got := r.journal(t); got[len(got)-1] != "book_pending:post_violation" {
		t.Fatalf("journal %v", got)
	}
	if touched, _, _ := r.w.Touched(ctx, id); !touched {
		t.Fatal("not touched")
	}
}

// pair creates two activities and links them as a transfer.
func (r *rig) pair(t *testing.T) (string, string) {
	t.Helper()
	out := r.bankRow(t, "PO", "wf-cash", wf.TypeWithdrawal, wf.StatusPosted, "2026-11-10", "40", "to savings")
	in := r.bankRow(t, "PI", "wf-cash2", wf.TypeDeposit, wf.StatusPosted, "2026-11-10", "40", "from checking")
	r.f.SetSpending(true, "wf-cash", "wf-cash2")
	if res, err := r.w.ConvertTransfer(ctx, out, in, "wf-cash", "wf-cash2"); err != nil || res.Outcome != Written {
		t.Fatalf("convert %+v %v", res, err)
	}
	return out, in
}

// A linked transfer is one unit: the other side's edit protects both, and an
// allowed write keeps both sides proven.
func TestLinkedPairIsOneUnit(t *testing.T) {
	r := newRig(t)
	out, in := r.pair(t)
	if res := r.update(t, MoveDate, out, Target{Day: "2026-11-11", Amount: dec("41")}, Options{}); res.Outcome != Written {
		t.Fatalf("untouched pair %+v", res)
	}
	if *r.f.Get(in).Amount != "41" || !strings.HasPrefix(r.f.Get(in).Date, "2026-11-10") {
		t.Fatalf("other side %+v", r.f.Get(in))
	}
	for _, id := range []string{out, in} {
		if touched, reasons, _ := r.w.Touched(ctx, id); touched {
			t.Fatalf("%s touched after our write: %v", id, reasons)
		}
	}
	// An edit of the other side that reaches only that side (an event tag)
	// still protects this one.
	r.f.SetSpending(true, "wf-cash", "wf-cash2")
	r.f.UserEvent(in, "ev1")
	res := r.update(t, MoveDate, out, Target{Day: "2026-11-12", Amount: dec("42")}, Options{})
	if res.Outcome != Unchanged || !res.Touched || *r.f.Get(out).Amount != "41" {
		t.Fatalf("touched other side %+v", res)
	}
	if touched, _, _ := r.w.Touched(ctx, out); touched {
		t.Fatal("this side itself is not touched")
	}
}

// The request check is independent of the builder: a tampered request is
// refused.
func TestCheckUpdateRefusesTampering(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
	v, err := r.w.read(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	perm := newFields(Status)
	good := func() map[string]any {
		u := buildUpdate(v, Target{Status: wf.StatusPosted}, perm, "op_x", r.w.loc(nil))
		u.body["splitReview"] = []wf.SplitEffect{}
		return u.body
	}
	if err := checkUpdate(good(), v, perm, r.w.loc(nil)); err != nil {
		t.Fatalf("good request refused: %v", err)
	}
	for name, tamper := range map[string]func(b map[string]any){
		"notes changed":    func(b map[string]any) { b["notes"] = "x" },
		"notes omitted":    func(b map[string]any) { delete(b, "notes") },
		"amount resent":    func(b map[string]any) { b["amount"] = "10" },
		"account changed":  func(b map[string]any) { b["accountId"] = "wf-cash2" },
		"date reformatted": func(b map[string]any) { b["activityDate"] = "2026-11-10" },
		"unknown field":    func(b map[string]any) { b["quantity"] = "1" },
		"foreign metadata": func(b map[string]any) { b["metadata"] = `{"enableBanking":{},"flow":{}}` },
		"no review":        func(b map[string]any) { delete(b, "splitReview") },
		"splits removed":   func(b map[string]any) { b["splitReview"] = []wf.SplitEffect{{"removedSplits": float64(1)}} },
		"type changed":     func(b map[string]any) { b["activityType"] = wf.TypeDeposit },
	} {
		b := good()
		tamper(b)
		if err := checkUpdate(b, v, perm, r.w.loc(nil)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPermittedTable(t *testing.T) {
	cases := []struct {
		in              Intent
		touched, linked bool
		want            []string
	}{
		{BookPending, false, false, []string{"amount", "date", "notes", "status", "type"}},
		{BookPending, true, false, []string{"status"}},
		{BookPending, false, true, []string{"amount", "date", "notes", "status"}},
		{MoveDate, true, false, []string{}},
		{VoidFromBank, true, false, []string{}},
		{UserBankFigures, true, false, []string{"amount", "date", "status"}},
		{UserMoveDate, true, false, []string{"date"}},
		{UserMoveDate, false, false, []string{"date", "notes"}},
		{UserVoid, true, false, []string{"status"}},
	}
	for _, c := range cases {
		if got := permitted(c.in, c.touched, c.linked, false).list(); !slices.Equal(got, c.want) {
			t.Errorf("%s touched=%v linked=%v: %v, want %v", c.in, c.touched, c.linked, got, c.want)
		}
	}
}

// A field a newer Wealthfolio adds to every row is not a user edit: the
// content check compares what the baseline holds.
func TestNewServerFieldIsNotAnEdit(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
	r.update(t, UpdatePending, id, Target{Notes: str("Shop 2")}, Options{})
	r.f.ExtraField(id, "addedByUpgrade", "x")
	if touched, reasons, _ := r.w.Touched(ctx, id); touched {
		t.Fatalf("touched: %v", reasons)
	}
}

// A lost response, then a user edit of a field the write did not send: the
// write is ours, but the row's state is not, so nothing of it is adopted.
func TestLostResponseThenEditOfAnotherField(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
	r.f.UserEdit(id, wffake.Edit{Notes: wffake.S("mine")})
	r.f.Mu.Lock()
	r.f.DropNextResponse = true
	r.f.Mu.Unlock()
	r.update(t, UserBankFigures, id, Target{Day: "2026-11-12"}, Options{})
	r.f.UserEdit(id, wffake.Edit{Status: wffake.S(wf.StatusVoid)})
	if res := r.update(t, UpdatePending, id, Target{Status: wf.StatusPending}, Options{}); res.Outcome != Unchanged || !res.StatusKept {
		t.Fatalf("result %+v", res)
	}
	if st := r.f.Get(id).Status; st != wf.StatusVoid {
		t.Fatalf("the user's VOID became %s", st)
	}
}

// An edit landing between our write and our re-read is not taken for ours.
func TestEditBetweenWriteAndReread(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
	r.f.UserEdit(id, wffake.Edit{Notes: wffake.S("mine")})
	r.f.AfterApply = func(op string, ids []string) {
		r.f.AfterApply = nil
		r.f.ModifyLocked(id, func(a *wffake.Activity) { a.Status, a.UpdatedAt = wf.StatusVoid, a.UpdatedAt+"x" })
	}
	r.update(t, UserBankFigures, id, Target{Day: "2026-11-12"}, Options{})
	if got := r.journal(t); got[len(got)-1] != "user_bank_figures:post_violation" {
		t.Fatalf("journal %v", got)
	}
	if res := r.update(t, UpdatePending, id, Target{Status: wf.StatusPending}, Options{}); res.Outcome != Unchanged || r.f.Get(id).Status != wf.StatusVoid {
		t.Fatalf("result %+v, status %s", res, r.f.Get(id).Status)
	}
}

// After an unproven write, the sidecar no longer knows its last status: a
// status the user then set, even one the sidecar once wrote, is kept.
func TestUnprovenWriteForgetsOurStatus(t *testing.T) {
	r := newRig(t)
	id := r.bankRow(t, "K1", "wf-cash", wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
	r.update(t, VoidFromBank, id, Target{Status: wf.StatusVoid}, Options{})
	r.f.Mu.Lock()
	r.f.DropNextResponse = true
	r.f.Mu.Unlock()
	r.update(t, UpdatePending, id, Target{Status: wf.StatusPending}, Options{})
	r.f.UserEdit(id, wffake.Edit{Status: wffake.S(wf.StatusVoid)})
	if res := r.update(t, BookPending, id, Target{Status: wf.StatusPending}, Options{}); res.Outcome != Unchanged || !res.StatusKept {
		t.Fatalf("result %+v", res)
	}
	if st := r.f.Get(id).Status; st != wf.StatusVoid {
		t.Fatalf("the user's VOID became %s", st)
	}
}
