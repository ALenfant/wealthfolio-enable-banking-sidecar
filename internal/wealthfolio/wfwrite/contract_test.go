//go:build contract

// Contract tests against a real Wealthfolio server container (DESIGN.md §17).
// They verify every API behaviour the sync engine relies on.
//
//	go test -tags contract ./internal/wealthfolio/wfwrite/
//
// WFEB_CONTRACT_WF_IMAGE overrides the image (default wealthfolio/wealthfolio:3.13.1).
package wfwrite

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfcontract"
)

// createAccount is test-only: the sidecar never creates accounts (DESIGN.md §1).
func createAccount(t *testing.T, wr *Writer, name, typ, currency string) wf.Account {
	t.Helper()
	var a wf.Account
	err := wr.conn.Mutate(context.Background(), http.MethodPost, "/accounts", map[string]any{
		"name": name, "accountType": typ, "currency": currency, "isDefault": false, "isActive": true,
		"trackingMode": wf.TrackingTransactions,
	}, &a)
	if err != nil {
		t.Fatalf("create account %s: %v", name, err)
	}
	return a
}

func ptr[T any](v T) *T { return &v }

func metadataJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestContract(t *testing.T) {
	base := wfcontract.Start(t)
	ctx := context.Background()
	st, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c, wr, err := Open(wf.Options{BaseURL: base, Password: wfcontract.Password}, st)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("version and auth", func(t *testing.T) {
		st, err := c.AuthStatus(ctx)
		if err != nil || !st.RequiresPassword {
			t.Fatalf("wf.AuthStatus = %+v, %v", st, err)
		}
		v, err := c.CheckVersion(ctx)
		if err != nil {
			t.Fatalf("CheckVersion: %v", err)
		}
		t.Logf("Wealthfolio %s", v)
		if ok, err := c.VerifyPassword(ctx, "wrong"); err != nil || ok {
			t.Fatalf("VerifyPassword(wrong) = %v, %v", ok, err)
		}
	})

	t.Run("profiles", func(t *testing.T) {
		st, err := c.ProfileState(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Profiles) == 0 {
			t.Fatal("no profiles")
		}
		// Explicit selection of the default profile works too.
		c.UseProfile(st.Profiles[0].ID)
		if _, err := c.Accounts(ctx, false); err != nil {
			t.Fatalf("Accounts with explicit profile: %v", err)
		}
	})

	cash := createAccount(t, wr, "Checking", wf.AccountTypeCash, "EUR")
	card := createAccount(t, wr, "Card", wf.AccountTypeCreditCard, "EUR")

	t.Run("accounts", func(t *testing.T) {
		accts, err := c.Accounts(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, a := range accts {
			if a.ID == cash.ID {
				found = true
				if a.TrackingMode != wf.TrackingTransactions || a.Currency != "EUR" || a.AccountType != wf.AccountTypeCash {
					t.Errorf("unexpected account %+v", a)
				}
			}
		}
		if !found {
			t.Fatal("created account not listed")
		}
	})

	newRow := func(acct wf.Account, typ, date, amount, status, recordID, notes string, meta map[string]any) wf.NewActivity {
		src := "eb:test:" + recordID
		return wf.NewActivity{
			AccountID: acct.ID, ActivityType: typ, ActivityDate: date, Amount: amount, Currency: "EUR",
			Status: status, Notes: ptr(notes), SourceSystem: "ENABLE_BANKING", SourceRecordID: src,
			IdempotencyKey: wf.SourceRecordKey(acct.ID, src), Metadata: metadataJSON(t, meta),
		}
	}

	var deposit, pending *wf.Activity
	t.Run("create posted and pending", func(t *testing.T) {
		var err error
		deposit, err = wr.Legacy().CreateActivity(ctx, newRow(cash, wf.TypeDeposit, "2026-11-02", "100.00", wf.StatusPosted, "D1", "salary",
			map[string]any{"enableBanking": map[string]any{"v": 1, "recordId": "D1"}, "other": "keep-me"}))
		if err != nil {
			t.Fatal(err)
		}
		pending, err = wr.Legacy().CreateActivity(ctx, newRow(cash, wf.TypeWithdrawal, "2026-11-03", "30.00", wf.StatusPending, "P1", "card pre-auth",
			map[string]any{"enableBanking": map[string]any{"v": 1, "recordId": "P1"}}))
		if err != nil {
			t.Fatal(err)
		}
		if pending.Status != wf.StatusPending {
			t.Fatalf("pending status = %q", pending.Status)
		}
	})

	t.Run("search shape and running balances", func(t *testing.T) {
		rows, err := c.SearchAll(ctx, wf.SearchRequest{AccountIDFilter: []string{cash.ID}, IncludeCashBalances: true})
		if err != nil {
			t.Fatal(err)
		}
		byID := map[string]wf.ActivityDetails{}
		for _, r := range rows {
			byID[r.ID] = r
		}
		d, p := byID[deposit.ID], byID[pending.ID]
		if d.Comment == nil || *d.Comment != "salary" {
			t.Errorf("comment = %v", d.Comment)
		}
		if d.SourceSystem == nil || *d.SourceSystem != "ENABLE_BANKING" {
			t.Errorf("sourceSystem = %v", d.SourceSystem)
		}
		if d.IdempotencyKey == nil || *d.IdempotencyKey != wf.SourceRecordKey(cash.ID, "eb:test:D1") {
			t.Errorf("idempotencyKey = %v", d.IdempotencyKey)
		}
		eb, _ := d.Metadata["enableBanking"].(map[string]any)
		if eb["recordId"] != "D1" {
			t.Errorf("metadata not returned as object: %#v", d.Metadata)
		}
		if d.CashBalance == nil || !decimalEq(*d.CashBalance, "100") || d.CashBalanceScope == nil || *d.CashBalanceScope != "ROW" {
			t.Errorf("posted row balance = %v scope %v", d.CashBalance, d.CashBalanceScope)
		}
		if p.CashBalance != nil {
			t.Errorf("pending row must not have a balance, got %v", *p.CashBalance)
		}
	})

	t.Run("duplicate key and check-duplicates", func(t *testing.T) {
		_, err := wr.Legacy().CreateActivity(ctx, newRow(cash, wf.TypeDeposit, "2026-11-02", "100.00", wf.StatusPosted, "D1", "again", map[string]any{}))
		var dup *wf.DuplicateError
		if !errors.As(err, &dup) || dup.ActivityID != deposit.ID {
			t.Fatalf("expected wf.DuplicateError for %s, got %v", deposit.ID, err)
		}
		dups, err := c.CheckDuplicates(ctx, []string{wf.SourceRecordKey(cash.ID, "eb:test:D1"), "nope"})
		if err != nil {
			t.Fatal(err)
		}
		if dups[wf.SourceRecordKey(cash.ID, "eb:test:D1")] != deposit.ID || len(dups) != 1 {
			t.Fatalf("CheckDuplicates = %v", dups)
		}
	})

	t.Run("idempotency key matches Wealthfolio import", func(t *testing.T) {
		var res struct {
			Summary struct {
				Imported int  `json:"imported"`
				Success  bool `json:"success"`
			} `json:"summary"`
			PersistedRows []struct {
				ActivityID string `json:"activityId"`
			} `json:"persistedRows"`
		}
		err := wr.conn.Mutate(ctx, http.MethodPost, "/activities/import", map[string]any{
			"activities": []map[string]any{{
				"accountId": cash.ID, "date": "2026-11-04", "symbol": "", "activityType": wf.TypeDeposit,
				"amount": "5", "currency": "EUR", "isDraft": false, "isValid": true,
				"sourceRecordId": "eb:test:IMPORT1",
			}},
		}, &res)
		if err != nil || !res.Summary.Success || res.Summary.Imported != 1 {
			t.Fatalf("import = %+v, %v", res, err)
		}
		dups, err := c.CheckDuplicates(ctx, []string{wf.SourceRecordKey(cash.ID, "eb:test:IMPORT1")})
		if err != nil {
			t.Fatal(err)
		}
		if len(dups) != 1 {
			t.Fatalf("our key does not match Wealthfolio's source-record key: %v", dups)
		}
	})

	t.Run("PUT semantics", func(t *testing.T) {
		before, err := c.GetActivity(ctx, pending.ID)
		if err != nil {
			t.Fatal(err)
		}
		// Promote: status only, amount omitted (kept), notes resent, metadata patch merged.
		upd, err := wr.Legacy().UpdateActivity(ctx, wf.ActivityUpdate{
			ID: pending.ID, AccountID: cash.ID, ActivityType: wf.TypeWithdrawal, ActivityDate: "2026-11-03",
			Currency: "EUR", Status: wf.StatusPosted, Notes: ptr("card pre-auth"),
			Metadata: metadataJSON(t, map[string]any{"enableBanking": map[string]any{"v": 1, "recordIds": []string{"P1", "B1"}}}),
		}, false)
		if err != nil {
			t.Fatal(err)
		}
		after, err := c.GetActivity(ctx, pending.ID)
		if err != nil {
			t.Fatal(err)
		}
		if after.Status != wf.StatusPosted || after.Amount == nil || !decimalEq(*after.Amount, "30") {
			t.Errorf("after promote: status %s amount %v", after.Status, after.Amount)
		}
		if !after.IsUserModified {
			t.Error("expected isUserModified after PUT (documented: every update sets it)")
		}
		if after.UpdatedAt == before.UpdatedAt || upd.UpdatedAt != after.UpdatedAt {
			t.Errorf("updatedAt: before %s, PUT response %s, after %s", before.UpdatedAt, upd.UpdatedAt, after.UpdatedAt)
		}
		if after.IdempotencyKey == nil || *after.IdempotencyKey != wf.SourceRecordKey(cash.ID, "eb:test:P1") {
			t.Errorf("idempotency key not preserved: %v", after.IdempotencyKey)
		}

		// Metadata shallow merge keeps other top-level keys.
		_, err = wr.Legacy().UpdateActivity(ctx, wf.ActivityUpdate{
			ID: deposit.ID, AccountID: cash.ID, ActivityType: wf.TypeDeposit, ActivityDate: "2026-11-02",
			Currency: "EUR", Notes: ptr("salary"),
			Metadata: metadataJSON(t, map[string]any{"enableBanking": map[string]any{"v": 2}}),
		}, false)
		if err != nil {
			t.Fatal(err)
		}
		d, _ := c.GetActivity(ctx, deposit.ID)
		if d.Metadata["other"] != "keep-me" {
			t.Errorf("metadata not merged: %#v", d.Metadata)
		}
		if eb, _ := d.Metadata["enableBanking"].(map[string]any); eb["v"] != float64(2) {
			t.Errorf("metadata patch not applied: %#v", d.Metadata)
		}

		// Omitting notes clears them.
		_, err = wr.Legacy().UpdateActivity(ctx, wf.ActivityUpdate{
			ID: deposit.ID, AccountID: cash.ID, ActivityType: wf.TypeDeposit, ActivityDate: "2026-11-02", Currency: "EUR",
		}, false)
		if err != nil {
			t.Fatal(err)
		}
		d, _ = c.GetActivity(ctx, deposit.ID)
		if d.Comment != nil && *d.Comment != "" {
			t.Errorf("expected notes cleared when omitted, got %q", *d.Comment)
		}
	})

	t.Run("VOID and revival", func(t *testing.T) {
		voidRow, err := wr.Legacy().CreateActivity(ctx, newRow(cash, wf.TypeWithdrawal, "2026-11-05", "7.00", wf.StatusPosted, "V1", "to void", map[string]any{}))
		if err != nil {
			t.Fatal(err)
		}
		balanceAt := func(id string) *string {
			rows, err := c.SearchAll(ctx, wf.SearchRequest{AccountIDFilter: []string{cash.ID}, IncludeCashBalances: true})
			if err != nil {
				t.Fatal(err)
			}
			var last *string
			for _, r := range rows {
				if r.Status == wf.StatusPosted && r.CashBalance != nil {
					last = r.CashBalance
				}
				if r.ID == id && r.Status != wf.StatusPosted && r.CashBalance != nil {
					t.Errorf("non-posted row %s has a balance", id)
				}
			}
			return last
		}
		withVoidPosted := balanceAt(voidRow.ID)
		if _, err := wr.Legacy().UpdateActivity(ctx, wf.ActivityUpdate{ID: voidRow.ID, AccountID: cash.ID, ActivityType: wf.TypeWithdrawal,
			ActivityDate: "2026-11-05", Currency: "EUR", Status: wf.StatusVoid, Notes: ptr("to void")}, false); err != nil {
			t.Fatal(err)
		}
		voided := balanceAt(voidRow.ID)
		if withVoidPosted == nil || voided == nil || decimalEq(*withVoidPosted, *voided) {
			t.Errorf("VOID did not change the running balance: %v → %v", withVoidPosted, voided)
		}
		if _, err := wr.Legacy().UpdateActivity(ctx, wf.ActivityUpdate{ID: voidRow.ID, AccountID: cash.ID, ActivityType: wf.TypeWithdrawal,
			ActivityDate: "2026-11-05", Currency: "EUR", Status: wf.StatusPosted, Notes: ptr("to void")}, false); err != nil {
			t.Fatalf("VOID → POSTED revival rejected: %v", err)
		}
		if got := balanceAt(voidRow.ID); got == nil || !decimalEq(*got, *withVoidPosted) {
			t.Errorf("revived balance = %v, want %v", got, *withVoidPosted)
		}
	})

	t.Run("credit card rules and sign", func(t *testing.T) {
		_, err := wr.Legacy().CreateActivity(ctx, newRow(card, wf.TypeDeposit, "2026-11-02", "10.00", wf.StatusPosted, "C0", "", map[string]any{}))
		if err == nil {
			t.Error("DEPOSIT on a credit card should be rejected")
		}
		if _, err := wr.Legacy().CreateActivity(ctx, newRow(card, wf.TypeWithdrawal, "2026-11-02", "120.00", wf.StatusPosted, "C1", "charge", map[string]any{})); err != nil {
			t.Fatal(err)
		}
		if _, err := wr.Legacy().CreateActivity(ctx, newRow(card, wf.TypeCredit, "2026-11-03", "20.00", wf.StatusPosted, "C2", "refund", map[string]any{})); err != nil {
			t.Fatalf("CREDIT on a credit card: %v", err)
		}
		rows, err := c.SearchAll(ctx, wf.SearchRequest{AccountIDFilter: []string{card.ID}, IncludeCashBalances: true})
		if err != nil {
			t.Fatal(err)
		}
		last := rows[len(rows)-1]
		if last.CashBalance == nil || !decimalEq(*last.CashBalance, "-100") {
			t.Errorf("card balance = %v, want -100 (owed is negative)", last.CashBalance)
		}
	})

	t.Run("search date filter and descending reference query", func(t *testing.T) {
		rows, err := c.SearchAll(ctx, wf.SearchRequest{AccountIDFilter: []string{cash.ID}, DateFrom: "2026-11-03", DateTo: "2026-11-03"})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].ID != pending.ID {
			t.Errorf("date-filtered rows = %d", len(rows))
		}
		resp, err := c.SearchActivities(ctx, wf.SearchRequest{PageSize: 1, AccountIDFilter: []string{cash.ID},
			DateTo: "2026-11-02", Sort: &wf.SortSpec{ID: "date", Desc: true}, IncludeCashBalances: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.Data) != 1 || resp.Data[0].ID != deposit.ID {
			t.Errorf("reference row = %+v", resp.Data)
		}
	})

	t.Run("archived accounts", func(t *testing.T) {
		arch := createAccount(t, wr, "Old checking", wf.AccountTypeCash, "EUR")
		if _, err := wr.Legacy().CreateActivity(ctx, newRow(arch, wf.TypeDeposit, "2026-03-01", "10", wf.StatusPosted, "eb:arch:1", "x", nil)); err != nil {
			t.Fatal(err)
		}
		var updated wf.Account
		if err := wr.conn.Mutate(ctx, http.MethodPut, "/accounts/"+arch.ID, map[string]any{
			"id": arch.ID, "name": arch.Name, "accountType": arch.AccountType, "isDefault": false, "isActive": true,
			"isArchived": true, "trackingMode": wf.TrackingTransactions,
		}, &updated); err != nil {
			t.Fatalf("archive: %v", err)
		}
		listed := func(includeArchived bool) *wf.Account {
			accts, err := c.Accounts(ctx, includeArchived)
			if err != nil {
				t.Fatal(err)
			}
			for i := range accts {
				if accts[i].ID == arch.ID {
					return &accts[i]
				}
			}
			return nil
		}
		if listed(false) != nil {
			t.Error("archived account listed without includeArchived")
		}
		if a := listed(true); a == nil || !a.IsArchived {
			t.Fatalf("archived account with includeArchived = %+v", a)
		}
		// Search hides the activities of archived accounts (the sidecar's
		// vanish guard and target check rely on knowing this).
		rows, err := c.SearchAll(ctx, wf.SearchRequest{AccountIDFilter: []string{arch.ID}})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("search on an archived account returns %d row(s)", len(rows))
		if len(rows) != 0 {
			t.Error("search returned rows of an archived account; the vanish guard assumption changed")
		}
	})

	t.Run("linked transfers expose sourceGroupId and delete together", func(t *testing.T) {
		other := createAccount(t, wr, "Savings", wf.AccountTypeCash, "EUR")
		out, err := wr.Legacy().CreateActivity(ctx, newRow(cash, "TRANSFER_OUT", "2026-03-05", "50", wf.StatusPosted, "xfer-out", "", nil))
		if err != nil {
			t.Fatal(err)
		}
		in, err := wr.Legacy().CreateActivity(ctx, newRow(other, "TRANSFER_IN", "2026-03-05", "50", wf.StatusPosted, "xfer-in", "", nil))
		if err != nil {
			t.Fatal(err)
		}
		if err := wr.conn.Mutate(ctx, http.MethodPost, "/activities/link", map[string]string{"activityAId": out.ID, "activityBId": in.ID}, nil); err != nil {
			t.Fatalf("link: %v", err)
		}
		for _, id := range []string{out.ID, in.ID} {
			a, err := c.GetActivity(ctx, id)
			if err != nil || a.SourceGroupID == nil || *a.SourceGroupID == "" {
				t.Fatalf("sourceGroupId of %s = %v, %v", id, a, err)
			}
		}
		// Deleting one side deletes the other: why undo never deletes linked rows.
		if _, err := wr.Legacy().DeleteActivity(ctx, out.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := c.GetActivity(ctx, in.ID); !errors.Is(err, wf.ErrNotFound) {
			t.Fatalf("the linked counterpart survived: %v", err)
		}
	})

	t.Run("convert a withdrawal and a deposit into a linked transfer", func(t *testing.T) {
		savings := createAccount(t, wr, "Joint", wf.AccountTypeCash, "EUR")
		eb := func(id string) map[string]any {
			return map[string]any{"enableBanking": map[string]any{"v": 1, "recordId": id}}
		}
		w, err := wr.Legacy().CreateActivity(ctx, newRow(cash, wf.TypeWithdrawal, "2026-04-02", "40", wf.StatusPosted, "CV-OUT", "to joint", eb("CV-OUT")))
		if err != nil {
			t.Fatal(err)
		}
		d, err := wr.Legacy().CreateActivity(ctx, newRow(savings, wf.TypeDeposit, "2026-04-02", "40", wf.StatusPosted, "CV-IN", "from main", eb("CV-IN")))
		if err != nil {
			t.Fatal(err)
		}
		out, in, err := wr.Legacy().ConvertToTransfer(ctx, w.ID, d.ID)
		if err != nil {
			t.Fatalf("convert: %v", err)
		}
		if out.ID != w.ID || in.ID != d.ID || out.UpdatedAt == "" || in.UpdatedAt == "" {
			t.Fatalf("returned out %+v in %+v", out, in)
		}
		var group string
		for _, x := range []struct{ id, typ string }{{w.ID, wf.TypeTransferOut}, {d.ID, wf.TypeTransferIn}} {
			a, err := c.GetActivity(ctx, x.id)
			if err != nil {
				t.Fatal(err)
			}
			if a.ActivityType != x.typ || a.SourceGroupID == nil || *a.SourceGroupID == "" {
				t.Fatalf("%s: type %s group %v", x.id, a.ActivityType, a.SourceGroupID)
			}
			if group == "" {
				group = *a.SourceGroupID
			} else if *a.SourceGroupID != group {
				t.Fatal("the two sides are in different groups")
			}
			if _, ok := a.Metadata["enableBanking"]; !ok {
				t.Errorf("%s lost the enableBanking metadata: %v", x.id, a.Metadata)
			}
			if flow, _ := a.Metadata["flow"].(map[string]any); flow == nil || flow["is_external"] != false {
				t.Errorf("%s flow metadata: %v", x.id, a.Metadata)
			}
			if a.Amount == nil || !decimalEq(*a.Amount, "40") || a.Status != wf.StatusPosted {
				t.Errorf("%s amount %v status %s", x.id, a.Amount, a.Status)
			}
		}

		// The sync's update keeps the type and sends only its own metadata:
		// the link and the flow marker survive.
		if _, err := wr.Legacy().UpdateActivity(ctx, wf.ActivityUpdate{ID: w.ID, AccountID: cash.ID, ActivityType: wf.TypeTransferOut,
			ActivityDate: "2026-04-02", Currency: "EUR", Status: wf.StatusPosted, Notes: ptr("to joint, updated"),
			Metadata: metadataJSON(t, eb("CV-OUT"))}, false); err != nil {
			t.Fatal(err)
		}
		a, err := c.GetActivity(ctx, w.ID)
		if err != nil {
			t.Fatal(err)
		}
		if a.SourceGroupID == nil || *a.SourceGroupID != group || a.ActivityType != wf.TypeTransferOut {
			t.Fatalf("after update: type %s group %v", a.ActivityType, a.SourceGroupID)
		}
		if flow, _ := a.Metadata["flow"].(map[string]any); flow == nil || flow["is_external"] != false {
			t.Errorf("flow marker lost after update: %v", a.Metadata)
		}

		// Retyping a linked row is refused: the sync must never send its own type.
		_, err = wr.Legacy().UpdateActivity(ctx, wf.ActivityUpdate{ID: w.ID, AccountID: cash.ID, ActivityType: wf.TypeWithdrawal,
			ActivityDate: "2026-04-02", Currency: "EUR", Status: wf.StatusPosted, Notes: ptr("x")}, false)
		var apiErr *wf.APIError
		if !errors.As(err, &apiErr) || apiErr.Status < 400 || apiErr.Status > 499 {
			t.Fatalf("retyping a linked row: %v", err)
		}

		// Converting again (rows already linked) is a 4xx.
		if _, _, err := wr.Legacy().ConvertToTransfer(ctx, w.ID, d.ID); !errors.As(err, &apiErr) || apiErr.Status < 400 || apiErr.Status > 499 {
			t.Fatalf("second convert: %v", err)
		}

		// A row the bank moves to another day is moved with its type kept:
		// each side of the transfer moves alone, and the pair stays linked.
		for _, x := range []struct{ id, acct, typ string }{{w.ID, cash.ID, wf.TypeTransferOut}, {d.ID, savings.ID, wf.TypeTransferIn}} {
			if _, err := wr.Legacy().UpdateActivity(ctx, wf.ActivityUpdate{ID: x.id, AccountID: x.acct, ActivityType: x.typ,
				ActivityDate: "2026-04-03", Currency: "EUR", Status: wf.StatusPosted, Notes: ptr("moved")}, false); err != nil {
				t.Fatalf("moving %s: %v", x.typ, err)
			}
			a, err := c.GetActivity(ctx, x.id)
			if err != nil {
				t.Fatal(err)
			}
			if wf.LocalDay(a.Date, time.UTC) != "2026-04-03" || a.SourceGroupID == nil || *a.SourceGroupID != group || a.ActivityType != x.typ {
				t.Fatalf("after moving %s: date %s type %s group %v", x.typ, a.Date, a.ActivityType, a.SourceGroupID)
			}
		}
	})

	t.Run("delete frees the key", func(t *testing.T) {
		row := newRow(cash, wf.TypeDeposit, "2026-11-06", "1.00", wf.StatusPosted, "DEL1", "", map[string]any{})
		a, err := wr.Legacy().CreateActivity(ctx, row)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := wr.Legacy().DeleteActivity(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := c.GetActivity(ctx, a.ID); !errors.Is(err, wf.ErrNotFound) {
			t.Fatalf("expected wf.ErrNotFound after delete, got %v", err)
		}
		if _, err := wr.Legacy().CreateActivity(ctx, row); err != nil {
			t.Fatalf("re-create after delete: %v", err)
		}
	})
}

// decimalEq compares decimal strings numerically enough for tests ("100" == "100.00").
func decimalEq(a, b string) bool {
	norm := func(s string) string {
		s = strings.TrimSpace(s)
		if strings.Contains(s, ".") {
			s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
		}
		if s == "-0" {
			s = "0"
		}
		return s
	}
	return norm(a) == norm(b)
}
