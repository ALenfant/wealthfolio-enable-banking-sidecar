package wealthfolio_test

import (
	"context"
	"net/http/httptest"
	"testing"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
)

func fakeClient(t *testing.T) (*wffake.Server, *wf.Client) {
	t.Helper()
	f := wffake.New()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := wf.New(wf.Options{BaseURL: srv.URL, Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func fakeRow(f *wffake.Server, id, account, typ string) {
	amt, src := "10", "src-"+id
	f.Insert(wf.ActivityDetails{ID: id, AccountID: account, ActivityType: typ, Date: "2026-11-01T00:00:00+00:00",
		Amount: &amt, Currency: "EUR", UpdatedAt: "u", SourceRecordID: &src})
}

// Extras are known only for activities Spending lists; what a rule set is
// not user data, anything else is. An activity outside Spending (Spending
// off, or its account not in it) is marked so: Wealthfolio refuses
// categories, splits and event tags there. One in Spending that the search
// does not list is unknown.
func TestActivityExtras(t *testing.T) {
	ctx := context.Background()
	f, c := fakeClient(t)
	accounts := map[string]string{}
	for id, typ := range map[string]string{"plain": wf.TypeWithdrawal, "rule": wf.TypeWithdrawal, "manual": wf.TypeWithdrawal,
		"split": wf.TypeDeposit, "event": wf.TypeDeposit} {
		fakeRow(f, id, "wf-cash", typ)
		accounts[id] = "wf-cash"
	}
	fakeRow(f, "outside", "wf-cash2", wf.TypeDeposit)
	accounts["outside"], accounts["gone"] = "wf-cash2", "wf-cash"

	x, err := c.ActivityExtras(ctx, accounts)
	if err != nil {
		t.Fatal(err)
	}
	for id := range accounts {
		if x[id].Known || !x[id].OutsideSpending || !x[id].NoHiddenData() {
			t.Errorf("%s with Spending off: %+v", id, x[id])
		}
	}

	f.SetSpending(true, "wf-cash")
	f.UserAssign("rule", "spending_categories", "cat_food", wf.SourceRule)
	f.UserAssign("manual", "spending_categories", "cat_food", wf.SourceManual)
	f.UserSplits("split")
	f.UserEvent("event", "ev1")
	if x, err = c.ActivityExtras(ctx, accounts); err != nil {
		t.Fatal(err)
	}
	want := map[string][3]bool{ // known, outside Spending, user data
		"plain": {true, false, false}, "rule": {true, false, false}, "manual": {true, false, true}, "split": {true, false, true},
		"event": {true, false, true}, "outside": {false, true, false}, "gone": {false, false, false},
	}
	for id, w := range want {
		if got := [3]bool{x[id].Known, x[id].OutsideSpending, x[id].UserData()}; got != w {
			t.Errorf("%s: known, outside, user data %v, want %v", id, got, w)
		}
		if x[id].NoHiddenData() != (w[0] || w[1]) {
			t.Errorf("%s: no hidden data %v", id, x[id].NoHiddenData())
		}
	}
}

// A raw read keeps fields the sidecar does not know.
func TestGetActivityRawKeepsUnknownFields(t *testing.T) {
	f, c := fakeClient(t)
	fakeRow(f, "a1", "wf-cash", wf.TypeDeposit)
	f.ExtraField("a1", "futureField", "kept")
	raw, d, err := c.GetActivityRaw(context.Background(), "a1")
	if err != nil || raw["futureField"] != "kept" || d.ID != "a1" || raw["comment"] != nil {
		t.Fatalf("%v %+v %v", raw, d, err)
	}
	if _, _, err := c.GetActivityRaw(context.Background(), "nope"); err == nil {
		t.Fatal("missing activity read")
	}
}
