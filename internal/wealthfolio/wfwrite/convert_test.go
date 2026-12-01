package wfwrite

import (
	"strings"
	"testing"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
)

func (r *rig) unlinkedPair(t *testing.T) (string, string) {
	t.Helper()
	out := r.bankRow(t, "PO", "wf-cash", wf.TypeWithdrawal, wf.StatusPosted, "2026-11-10", "40", "to savings")
	in := r.bankRow(t, "PI", "wf-cash2", wf.TypeDeposit, wf.StatusPosted, "2026-11-10", "40", "from checking")
	return out, in
}

func (r *rig) convert(t *testing.T, out, in string) ConvertResult {
	t.Helper()
	res, err := r.w.ConvertTransfer(ctx, out, in, "wf-cash", "wf-cash2")
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// Two untouched sides Spending can vouch for are linked, checked, and stay
// the sidecar's.
func TestConvertUntouchedPair(t *testing.T) {
	r := newRig(t)
	r.f.SetSpending(true, "wf-cash", "wf-cash2")
	out, in := r.unlinkedPair(t)
	r.f.UserAssign(out, "spending_categories", "cat_x", wf.SourceRule)
	res := r.convert(t, out, in)
	if res.Outcome != Written || res.Out.ActivityType != wf.TypeTransferOut || res.In.ActivityType != wf.TypeTransferIn {
		t.Fatalf("result %+v", res)
	}
	if got := r.journal(t); got[len(got)-1] != "convert_transfer:ok" {
		t.Fatalf("journal %v", got)
	}
	if r.touched(t, out) || r.touched(t, in) {
		t.Fatal("touched after our conversion")
	}
}

// A conversion clears categories and retypes both rows, so it waits for
// proof that neither side is the user's.
func TestConvertSkipsWhatMayBeTheUsers(t *testing.T) {
	cases := map[string]func(r *rig, out, in string){
		"notes edited":    func(r *rig, out, in string) { r.f.UserEdit(in, wffake.Edit{Notes: wffake.S("mine")}) },
		"manual category": func(r *rig, out, in string) { r.f.UserAssign(out, "spending_categories", "cat_x", wf.SourceManual) },
		"split":           func(r *rig, out, in string) { r.f.UserSplits(in) },
		"event tag":       func(r *rig, out, in string) { r.f.UserEvent(out, "ev1") },
		"already linked":  func(r *rig, out, in string) { r.f.UserLink(out, in) },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.f.SetSpending(true, "wf-cash", "wf-cash2")
			out, in := r.unlinkedPair(t)
			change(r, out, in)
			n := r.f.Converts
			if res := r.convert(t, out, in); res.Outcome != Unchanged || len(res.Reasons) == 0 || r.f.Converts != n {
				t.Fatalf("result %+v", res)
			}
		})
	}
}

// Outside Spending, Wealthfolio refuses categories, splits and event tags,
// so a side there has none and the pair is linked. The journal records that
// the side was outside Spending.
func TestConvertOutsideSpending(t *testing.T) {
	cases := map[string]func(r *rig){
		"Spending off":             func(r *rig) { r.f.SetSpending(false) },
		"one side not in Spending": func(r *rig) { r.f.SetSpending(true, "wf-cash") },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			out, in := r.unlinkedPair(t)
			change(r)
			if res := r.convert(t, out, in); res.Outcome != Written {
				t.Fatalf("result %+v", res)
			}
			if got := r.journal(t); got[len(got)-1] != "convert_transfer:ok" {
				t.Fatalf("journal %v", got)
			}
			var extras string
			if err := r.st.DB.QueryRow(`SELECT extras_json FROM wf_write_journal ORDER BY id DESC LIMIT 1`).Scan(&extras); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(extras, `"OutsideSpending":true`) {
				t.Fatalf("extras %s", extras)
			}
		})
	}
}

// What an account kept from an earlier time in Spending cannot be seen once
// it is out (DESIGN.md §19): a conversion clears such a category. Splits are
// still protected, because the conversion's review would remove them.
func TestConvertOutsideSpendingLimits(t *testing.T) {
	r := newRig(t)
	r.f.SetSpending(true, "wf-cash", "wf-cash2")
	out, in := r.unlinkedPair(t)
	r.f.UserAssign(out, "spending_categories", "cat_x", wf.SourceManual)
	r.f.SetSpending(false)
	if res := r.convert(t, out, in); res.Outcome != Written || len(r.f.Assignments(out)) != 0 {
		t.Fatalf("result %+v, assignments %v", res, r.f.Assignments(out))
	}

	r = newRig(t)
	r.f.SetSpending(true, "wf-cash", "wf-cash2")
	out, in = r.unlinkedPair(t)
	r.f.UserSplits(in)
	r.f.SetSpending(false)
	if res := r.convert(t, out, in); res.Outcome != Refused || r.f.SplitCount(in) == 0 {
		t.Fatalf("result %+v, splits %d", res, r.f.SplitCount(in))
	}
}

// An edit between the review and the conversion makes Wealthfolio refuse it.
func TestConvertRefusedAfterAnEdit(t *testing.T) {
	r := newRig(t)
	r.f.SetSpending(true, "wf-cash", "wf-cash2")
	out, in := r.unlinkedPair(t)
	r.f.BeforeApply = func(op string, ids []string) {
		r.f.BeforeApply = nil
		r.f.UserEdit(in, wffake.Edit{Notes: wffake.S("mine")})
	}
	if res := r.convert(t, out, in); res.Outcome != Conflict {
		t.Fatalf("result %+v", res)
	}
	if a := r.f.Get(in); a.ActivityType != wf.TypeDeposit || !strings.Contains(*a.Comment, "mine") {
		t.Fatalf("row %+v", a)
	}
}
