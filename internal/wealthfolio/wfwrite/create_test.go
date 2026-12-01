package wfwrite

import (
	"errors"
	"testing"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
)

func newActivity(key string) wf.NewActivity {
	notes := "Shop"
	return wf.NewActivity{AccountID: "wf-cash", ActivityType: wf.TypeWithdrawal, ActivityDate: "2026-11-10", Amount: "10",
		Currency: "EUR", Status: wf.StatusPending, Notes: &notes, SourceSystem: "ENABLE_BANKING", SourceRecordID: key,
		IdempotencyKey: key, Metadata: `{"enableBanking":{"v":1}}`}
}

func (r *rig) touched(t *testing.T, id string) bool {
	t.Helper()
	touched, _, err := r.w.Touched(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return touched
}

// A create is journaled, carries its operation id, is checked against the
// request and becomes the activity's baseline.
func TestCreateIsCheckedAndProven(t *testing.T) {
	r := newRig(t)
	a, err := r.w.Create(ctx, CreateFromBank, newActivity("K1"))
	if err != nil {
		t.Fatal(err)
	}
	if opOf(r.f.Raw(a.ID)) == "" || r.touched(t, a.ID) {
		t.Fatalf("row %v", r.f.Raw(a.ID))
	}
	if got := r.journal(t); len(got) != 1 || got[0] != "create_from_bank:ok" {
		t.Fatalf("journal %v", got)
	}
	if _, err := r.w.Create(ctx, CreateFromBank, newActivity("K1")); !errors.Is(err, wf.ErrDuplicate) {
		t.Fatalf("duplicate: %v", err)
	}
}

// A created activity that differs from the request is not taken for ours.
func TestCreateChangedBeforeTheReread(t *testing.T) {
	r := newRig(t)
	r.f.AfterApply = func(op string, ids []string) {
		r.f.AfterApply = nil
		for _, id := range []string{"act1"} {
			r.f.ModifyLocked(id, func(a *wffake.Activity) { a.Notes = str("mine") })
		}
	}
	a, err := r.w.Create(ctx, CreateFromBank, newActivity("K1"))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.journal(t); got[0] != "create_from_bank:post_violation" || !r.touched(t, a.ID) {
		t.Fatalf("journal %v", got)
	}
}

// A create whose response was lost is proven ours when its key is found.
func TestLostCreateProvenOnAdopt(t *testing.T) {
	r := newRig(t)
	r.f.Mu.Lock()
	r.f.DropNextResponse = true
	r.f.Mu.Unlock()
	if _, err := r.w.Create(ctx, CreateFromBank, newActivity("K1")); err == nil {
		t.Fatal("no error")
	}
	_, err := r.w.Create(ctx, CreateFromBank, newActivity("K1"))
	var dup *wf.DuplicateError
	if !errors.As(err, &dup) {
		t.Fatalf("retry: %v", err)
	}
	res, err := r.w.Adopt(ctx, dup.ActivityID)
	if err != nil || res.Touched {
		t.Fatalf("adopt %+v %v", res, err)
	}
	if got := r.journal(t); got[0] != "create_from_bank:ok" {
		t.Fatalf("journal %v", got)
	}
}

// A lost create the user then edited is the user's.
func TestLostCreateThenUserEdit(t *testing.T) {
	r := newRig(t)
	r.f.Mu.Lock()
	r.f.DropNextResponse = true
	r.f.Mu.Unlock()
	_, _ = r.w.Create(ctx, CreateFromBank, newActivity("K1"))
	r.f.UserEdit("act1", wffake.Edit{Notes: wffake.S("mine")})
	if res, err := r.w.Adopt(ctx, "act1"); err != nil || !res.Touched {
		t.Fatalf("adopt %+v %v", res, err)
	}
}

// An activity the sidecar has no record of is untouched only with proof.
func TestAdoptWithoutHistory(t *testing.T) {
	r := newRig(t)
	r.f.SetSpending(true, "wf-cash")
	amt := "10"
	row := func(id string, modified bool) {
		src := "src-" + id
		r.f.Insert(wf.ActivityDetails{ID: id, AccountID: "wf-cash", ActivityType: wf.TypeWithdrawal, Status: wf.StatusPending,
			Date: "2026-11-10T00:00:00+00:00", Amount: &amt, Currency: "EUR", UpdatedAt: "u-" + id, SourceRecordID: &src,
			IsUserModified: modified})
	}
	row("clean", false)
	row("modified", true)
	row("categorised", false)
	r.f.UserAssign("categorised", "spending_categories", "cat_food", wf.SourceManual)
	for id, want := range map[string]bool{"clean": false, "modified": true, "categorised": true} {
		if res, err := r.w.Adopt(ctx, id); err != nil || res.Touched != want {
			t.Errorf("%s: %+v %v", id, res, err)
		}
	}
	// What the sidecar knows wins over the row's flag.
	if res, _ := r.w.Adopt(ctx, "modified"); !res.Touched {
		t.Fatal("a touched activity was adopted afresh")
	}
	// An adopted status is not the sidecar's: once the user touches the
	// row, the bank does not change it.
	r.f.UserEdit("clean", wffake.Edit{Notes: wffake.S("mine")})
	if res := r.update(t, BookPending, "clean", Target{Status: wf.StatusPosted}, Options{}); res.Outcome != Unchanged || !res.StatusKept {
		t.Fatalf("book %+v", res)
	}
}

// A create refused for another reason than a duplicate key is returned as
// is, and journaled as failed.
func TestCreateRefusedForAnotherReason(t *testing.T) {
	r := newRig(t)
	bad := newActivity("K2")
	bad.AccountID, bad.ActivityType = "wf-card", wf.TypeDeposit
	_, err := r.w.Create(ctx, CreateFromBank, bad)
	var apiErr *wf.APIError
	if errors.Is(err, wf.ErrDuplicate) || !errors.As(err, &apiErr) || apiErr.Status != 400 {
		t.Fatalf("expected plain 400, got %v", err)
	}
	if got := r.journal(t); len(got) != 1 || got[0] != "create_from_bank:failed" {
		t.Fatalf("journal %v", got)
	}
}
