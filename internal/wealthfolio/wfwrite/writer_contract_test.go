//go:build contract

package wfwrite

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfcontract"
)

// The write pipeline against a real Wealthfolio: what the fake proves holds
// on the server too, the after-write check included.
func TestWriterAgainstWealthfolio(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	_, w, err := Open(wf.Options{BaseURL: wfcontract.Start(t), Password: wfcontract.Password}, st)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{w: w, st: st}
	cash := createAccount(t, w, "Checking", wf.AccountTypeCash, "EUR").ID
	savings := createAccount(t, w, "Savings", wf.AccountTypeCash, "EUR").ID
	if err := w.conn.Mutate(ctx, http.MethodPut, "/spending/settings", map[string]any{"enabled": true, "accountIds": []string{cash, savings}}, nil); err != nil {
		t.Fatal(err)
	}
	// userPut edits an activity as Wealthfolio's form does: every field back.
	userPut := func(id string, change map[string]any) {
		t.Helper()
		raw, _, err := w.wf.GetActivityRaw(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		body := map[string]any{"id": id, "accountId": raw["accountId"], "activityType": raw["activityType"], "activityDate": raw["date"],
			"currency": raw["currency"], "notes": raw["comment"], "amount": raw["amount"], "status": raw["status"]}
		for k, v := range change {
			body[k] = v
		}
		if err := w.conn.Mutate(ctx, http.MethodPut, "/activities", body, nil); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("untouched: booked with the bank's figures, checked, still untouched", func(t *testing.T) {
		id := r.bankRow(t, "C-K1", cash, wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
		res := r.update(t, BookPending, id, Target{Notes: str("Shop booked"), Amount: dec("10.00"), Status: wf.StatusPosted}, Options{})
		if res.Outcome != Written || res.Touched {
			t.Fatalf("result %+v", res)
		}
		if got := r.journal(t); got[len(got)-1] != "book_pending:ok" {
			t.Fatalf("journal %v", got)
		}
		if touched, reasons, _ := w.Touched(ctx, id); touched {
			t.Fatalf("touched after our write: %v", reasons)
		}
	})

	t.Run("touched: only the status moves", func(t *testing.T) {
		id := r.bankRow(t, "C-K2", cash, wf.TypeWithdrawal, wf.StatusPending, "2026-11-10", "10", "Shop")
		userPut(id, map[string]any{"notes": "mine"})
		res := r.update(t, BookPending, id, Target{Notes: str("Shop booked"), Day: "2026-11-11", Amount: dec("12"), Status: wf.StatusPosted}, Options{})
		if res.Outcome != Written || !res.Touched || !slices.Equal(res.Dropped, []Field{Amount, Date, Notes}) {
			t.Fatalf("result %+v", res)
		}
		if got := r.journal(t); got[len(got)-1] != "book_pending:ok" {
			t.Fatalf("journal %v", got)
		}
		_, a, _ := w.wf.GetActivityRaw(ctx, id)
		if *a.Comment != "mine" || !decimalEq(*a.Amount, "10") || a.Status != wf.StatusPosted {
			t.Fatalf("row %+v", a)
		}
	})

	t.Run("a manual category makes the row the user's", func(t *testing.T) {
		id := r.bankRow(t, "C-K3", cash, wf.TypeWithdrawal, wf.StatusPosted, "2026-11-10", "10", "Shop")
		if touched, reasons, _ := w.Touched(ctx, id); touched {
			t.Fatalf("touched: %v", reasons)
		}
		if err := w.conn.Mutate(ctx, http.MethodPut, "/spending/activities/"+id+"/assignments",
			map[string]any{"taxonomyId": "spending_categories", "categoryId": "cat_shopping"}, nil); err != nil {
			t.Fatal(err)
		}
		if touched, _, _ := w.Touched(ctx, id); !touched {
			t.Fatal("a manual category is not seen")
		}
	})

	t.Run("splits are not deleted without the user's confirmation", func(t *testing.T) {
		id := r.bankRow(t, "C-K4", cash, wf.TypeWithdrawal, wf.StatusPosted, "2026-11-10", "25", "Shop")
		if err := w.conn.Mutate(ctx, http.MethodPut, "/spending/activities/"+id+"/splits", []map[string]any{
			{"taxonomyId": "spending_categories", "categoryId": "cat_shopping", "amount": "15"},
			{"taxonomyId": "spending_categories", "categoryId": "cat_food", "amount": "10"}}, nil); err != nil {
			t.Fatal(err)
		}
		if res := r.update(t, UserBankFigures, id, Target{Amount: dec("26")}, Options{}); res.Outcome != Refused ||
			!strings.Contains(res.Err.Error(), "splits") {
			t.Fatalf("result %+v", res)
		}
		if res := r.update(t, UserBankFigures, id, Target{Amount: dec("26")}, Options{RemoveSplits: true}); res.Outcome != Written {
			t.Fatalf("confirmed %+v", res)
		}
	})

	t.Run("conversion: untouched sides linked, checked and still untouched", func(t *testing.T) {
		out := r.bankRow(t, "C-CO", cash, wf.TypeWithdrawal, wf.StatusPosted, "2026-11-10", "30", "to savings")
		in := r.bankRow(t, "C-CI", savings, wf.TypeDeposit, wf.StatusPosted, "2026-11-10", "30", "from checking")
		res, err := w.ConvertTransfer(ctx, out, in, cash, savings)
		if err != nil || res.Outcome != Written {
			t.Fatalf("result %+v %v", res, err)
		}
		if got := r.journal(t); got[len(got)-1] != "convert_transfer:ok" {
			t.Fatalf("journal %v", got)
		}
		for _, id := range []string{out, in} {
			if touched, reasons, _ := w.Touched(ctx, id); touched {
				t.Fatalf("%s touched after our conversion: %v", id, reasons)
			}
		}
	})

	t.Run("conversion: a side with a manual category is left alone", func(t *testing.T) {
		out := r.bankRow(t, "C-CO2", cash, wf.TypeWithdrawal, wf.StatusPosted, "2026-11-10", "31", "to savings")
		in := r.bankRow(t, "C-CI2", savings, wf.TypeDeposit, wf.StatusPosted, "2026-11-10", "31", "from checking")
		if err := w.conn.Mutate(ctx, http.MethodPut, "/spending/activities/"+out+"/assignments",
			map[string]any{"taxonomyId": "spending_categories", "categoryId": "cat_shopping"}, nil); err != nil {
			t.Fatal(err)
		}
		if res, err := w.ConvertTransfer(ctx, out, in, cash, savings); err != nil || res.Outcome != Unchanged {
			t.Fatalf("result %+v %v", res, err)
		}
	})

	t.Run("linked pair: both sides written, checked and still untouched", func(t *testing.T) {
		out := r.bankRow(t, "C-PO", cash, wf.TypeWithdrawal, wf.StatusPosted, "2026-11-10", "40", "to savings")
		in := r.bankRow(t, "C-PI", savings, wf.TypeDeposit, wf.StatusPosted, "2026-11-10", "40", "from checking")
		if res, err := w.ConvertTransfer(ctx, out, in, cash, savings); err != nil || res.Outcome != Written {
			t.Fatalf("convert %+v %v", res, err)
		}
		res := r.update(t, MoveDate, out, Target{Day: "2026-11-11", Amount: dec("41")}, Options{})
		if res.Outcome != Written {
			t.Fatalf("result %+v", res)
		}
		if got := r.journal(t); got[len(got)-1] != "move_date:ok" {
			t.Fatalf("journal %v", got)
		}
		for _, id := range []string{out, in} {
			if touched, reasons, _ := w.Touched(ctx, id); touched {
				t.Fatalf("%s touched after our write: %v", id, reasons)
			}
		}
		userPut(in, map[string]any{"notes": "mine"})
		if res := r.update(t, MoveDate, out, Target{Day: "2026-11-12"}, Options{}); res.Outcome != Unchanged || !res.Touched {
			t.Fatalf("after the other side's edit %+v", res)
		}
	})
}
