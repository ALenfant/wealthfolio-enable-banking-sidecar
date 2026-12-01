package syncer

import (
	"testing"
	"time"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

// reappeared imports two transactions for bank account 1, then the same real
// account comes back through a new session under a new identity (bank account
// 2), mapped to the same Wealthfolio account.
func reappeared(t *testing.T) (*harness, int64) {
	t.Helper()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x"), btx("E2", "2026-11-11", "-3", "DBIT", "y")}}
	h.run(t, attended)
	q := h.e.Store.Q
	if err := q.UpsertSession(h.ctx, db.UpsertSessionParams{SessionID: "sess-2", AppID: testAppID, AspspName: "Mock ASPSP",
		AspspCountry: "FI", Status: eb.SessionAuthorized, ValidUntil: "2027-06-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	id2, err := q.UpsertBankAccount(h.ctx, db.UpsertBankAccountParams{IdentificationHash: "hash-NEW", Currency: "EUR"})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.UpsertBankAccountSource(h.ctx, db.UpsertBankAccountSourceParams{BankAccountID: id2, SessionID: "sess-2", AccountUid: store.Str("uid-2")}); err != nil {
		t.Fatal(err)
	}
	return h, id2
}

func TestPreviewFlagsOtherAccountsImports(t *testing.T) {
	t.Parallel()
	h, id2 := reappeared(t)
	p := "p1"
	_ = h.e.Store.Q.UpsertMapping(h.ctx, db.UpsertMappingParams{BankAccountID: id2, WfProfileID: &p, WfAccountID: "wf-cash",
		WfAccountType: "CASH", Currency: "EUR", StartDate: "2026-10-01", Enabled: 1, Now: "t"})
	rep, err := h.e.Run(h.ctx, Trigger{Name: "preview", PSU: present.PSU, DryRun: true, Only: []int64{id2}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range rep.Accounts[0].Preview.Creates {
		if len(c.Overlaps) != 1 || !c.Suggested {
			t.Fatalf("another bank account's import not flagged: %+v", c)
		}
	}
	// The account's own imports are never overlaps of its own preview.
	if pv := mustPreview(t, h, 1); len(pv.Creates) != 0 {
		t.Fatalf("own preview %+v", pv)
	}
}

func mustPreview(t *testing.T, h *harness, id int64) *Preview {
	t.Helper()
	rep, err := h.e.Run(h.ctx, Trigger{Name: "preview", PSU: present.PSU, DryRun: true, Only: []int64{id}})
	if err != nil || rep.Accounts[0].Preview == nil {
		return &Preview{}
	}
	return rep.Accounts[0].Preview
}

func TestMergeIntoKnownAccount(t *testing.T) {
	t.Parallel()
	h, id2 := reappeared(t)
	q := h.e.Store.Q
	if err := h.e.MergeBankAccount(h.ctx, id2, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := q.GetBankAccount(h.ctx, id2); err == nil {
		t.Fatal("the new bank account still exists")
	}
	srcs, _ := q.ListSourcesForAccount(h.ctx, 1)
	found := false
	for _, s := range srcs {
		found = found || s.SessionID == "sess-2"
	}
	if !found {
		t.Fatalf("the new session's source was not moved: %+v", srcs)
	}
	if got, err := q.GetBankAccountByAlias(h.ctx, db.GetBankAccountByAliasParams{IdentificationHash: "hash-NEW", Currency: "EUR"}); err != nil || got != 1 {
		t.Fatalf("alias = %d, %v", got, err)
	}
	// The old consent expires: syncing through the new session creates nothing.
	_ = q.SetSessionStatus(h.ctx, db.SetSessionStatusParams{Status: eb.SessionExpired, SessionID: "sess"})
	*h.now = h.now.Add(12 * time.Hour)
	if ar := h.run(t, scheduled); ar.Status != StatusOK || ar.Created != 0 || ar.Unchanged != 2 {
		t.Fatalf("after merge: %+v", ar)
	}
}

func TestMergeRefusesAccountWithHistory(t *testing.T) {
	t.Parallel()
	h, id2 := reappeared(t)
	if err := h.e.MergeBankAccount(h.ctx, 1, id2); err == nil {
		t.Fatal("merged an account that has its own imported history")
	}
}

// Two different accounts of one connection must never be merged.
func TestMergeRefusesAccountsOfSameSession(t *testing.T) {
	t.Parallel()
	h, id2 := reappeared(t)
	q := h.e.Store.Q
	// Bank account 2 is listed by the same session as account 1: a distinct account.
	if err := q.UpsertBankAccountSource(h.ctx, db.UpsertBankAccountSourceParams{BankAccountID: id2, SessionID: "sess", AccountUid: store.Str("uid-other")}); err != nil {
		t.Fatal(err)
	}
	if err := h.e.MergeBankAccount(h.ctx, id2, 1); err == nil {
		t.Fatal("merged two accounts listed by the same bank connection")
	}
	srcs, _ := q.ListSourcesForAccount(h.ctx, 1)
	for _, s := range srcs {
		if s.SessionID == "sess" && *s.AccountUid != "uid-1" {
			t.Fatalf("account 1's uid was overwritten: %+v", s)
		}
	}
}

func TestResetClearsLastSuccess(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x")}}
	h.run(t, attended)
	if err := h.e.ForgetAccount(h.ctx, 1); err != nil {
		t.Fatal(err)
	}
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); m.LastSuccessAt != nil {
		t.Fatalf("last success kept after a reset: %v", *m.LastSuccessAt)
	}
}
