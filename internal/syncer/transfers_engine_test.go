package syncer

import (
	"log/slog"
	"strings"
	"testing"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
)

// transferHarness has two bank accounts mapped to two Wealthfolio cash
// accounts, with transfer linking on since 2026-11-01.
func transferHarness(t *testing.T) (*harness, int64, int64) { return transferHarnessOn(t, simulated) }

func transferHarnessOn(t *testing.T, b wfBackend) (*harness, int64, int64) {
	t.Helper()
	h := setupOn(t, b, "CASH", "", "EUR")
	q := h.e.Store.Q
	id2, err := q.UpsertBankAccount(h.ctx, db.UpsertBankAccountParams{IdentificationHash: "hash-2", Currency: "EUR"})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.UpsertBankAccountSource(h.ctx, db.UpsertBankAccountSourceParams{BankAccountID: id2, SessionID: "sess", AccountUid: store.Str("uid-2")}); err != nil {
		t.Fatal(err)
	}
	p := "p1"
	if b.real {
		p = ""
	}
	if err := q.UpsertMapping(h.ctx, db.UpsertMappingParams{BankAccountID: id2, WfProfileID: &p, WfAccountID: h.cash2,
		WfAccountType: "CASH", Currency: "EUR", StartDate: "2026-10-01", Enabled: 1, Now: "2026-11-17T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	tu := h.e.Tuning
	tu.TransfersLink, tu.TransferKeywords, tu.TransferWindowDays, tu.TransfersSince = true, []string{"VIR"}, 3, "2026-11-01T00:00:00Z"
	h.e.SetTuning(tu)
	// Spending shows what the user set on either side.
	h.srv.SetSpending(true, h.cash, h.cash2)
	return h, 1, id2
}

// runOnly syncs one bank account, its bank serving txs.
func (h *harness) runOnly(t *testing.T, id int64, txs ...eb.Transaction) *Report {
	t.Helper()
	h.bank.pages = [][]eb.Transaction{txs}
	trig := attended
	trig.Only = []int64{id}
	rep, err := h.e.Run(h.ctx, trig)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return rep
}

func onlyEntry(t *testing.T, h *harness, id int64) db.LedgerEntry {
	t.Helper()
	es, err := h.e.Store.Q.ListLedgerEntries(h.ctx, id)
	if err != nil || len(es) != 1 {
		t.Fatalf("entries of %d: %+v, %v", id, es, err)
	}
	return es[0]
}

func transfersOf(rep *Report) TransferReport {
	if rep.Transfers == nil {
		return TransferReport{}
	}
	return *rep.Transfers
}

func TestTransferConvertedOnceBothSidesArrive(t *testing.T) {
	t.Parallel()
	h, id1, id2 := transferHarness(t)
	rep := h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR INST to joint"))
	if h.wf.Converts != 0 || transfersOf(rep).Linked != 0 {
		t.Fatalf("converted with one side only: %+v", rep.Transfers)
	}
	rep = h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if h.wf.Converts != 1 || transfersOf(rep).Linked != 1 {
		t.Fatalf("converts %d, report %+v", h.wf.Converts, rep.Transfers)
	}
	out, in := onlyEntry(t, h, id1), onlyEntry(t, h, id2)
	for _, e := range []db.LedgerEntry{out, in} {
		touched, reasons, err := h.e.W.Touched(h.ctx, *e.WfActivityID)
		if e.TransferLinkedAt == nil || err != nil || touched {
			t.Errorf("entry %d: linked %v, touched after our conversion %v %v (%v)", e.ID, e.TransferLinkedAt, touched, reasons, err)
		}
	}
	if h.wf.Get(*out.WfActivityID).ActivityType != wf.TypeTransferOut || h.wf.Get(*in.WfActivityID).ActivityType != wf.TypeTransferIn {
		t.Fatal("activities not retyped")
	}

	// Later runs leave the pair alone.
	h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR INST to joint"))
	rep = h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if h.wf.Converts != 1 || transfersOf(rep).Failed != 0 || h.wf.Get(*out.WfActivityID).ActivityType != wf.TypeTransferOut {
		t.Fatalf("second pass: converts %d, report %+v", h.wf.Converts, rep.Transfers)
	}
}

func TestTransferLinkingOff(t *testing.T) {
	t.Parallel()
	h, id1, id2 := transferHarness(t)
	tu := h.e.TuningNow()
	tu.TransfersLink = false
	h.e.SetTuning(tu)
	h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
	rep := h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if h.wf.Converts != 0 || rep.Transfers != nil {
		t.Fatalf("converted while off: %+v", rep.Transfers)
	}
}

// Rows recorded again after "forget history" find their activities already
// in Wealthfolio; they keep the age of their transaction day, so rows
// imported before transfer linking was turned on are still not converted.
func TestForgottenHistoryReimportedKeepsItsAge(t *testing.T) {
	t.Parallel()
	h, id1, id2 := transferHarness(t)
	tu := h.e.TuningNow()
	tu.TransfersLink = false
	h.e.SetTuning(tu)
	out, in := btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"), btx("I1", "2026-11-14", "40", "CRDT", "VIR from main")
	h.runOnly(t, id1, out)
	h.runOnly(t, id2, in)
	*h.now = h.now.AddDate(0, 0, 1)
	tu.TransfersLink, tu.TransfersSince = true, ts(*h.now)
	h.e.SetTuning(tu)
	for _, id := range []int64{id1, id2} {
		if err := h.e.ForgetAccount(h.ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	h.runOnly(t, id1, out)
	h.runOnly(t, id2, in)
	if e := onlyEntry(t, h, id1); e.State != StateConfirmed || e.FirstSeenAt != "2026-11-14T00:00:00Z" {
		t.Fatalf("re-recorded entry: state %s, first seen %s", e.State, e.FirstSeenAt)
	}
	if h.wf.Converts != 0 {
		t.Fatalf("rows imported before linking was turned on were converted (converts=%d)", h.wf.Converts)
	}
}

// A side whose activity is not in the Wealthfolio account its mapping names
// (the mapping was changed under it) is never converted.
func TestTransferSkippedWhenAnActivityIsInAnotherAccount(t *testing.T) {
	t.Parallel()
	h, id1, id2 := transferHarness(t)
	tu := h.e.TuningNow()
	tu.TransfersLink = false
	h.e.SetTuning(tu)
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET wf_account_id = 'wf-cash' WHERE bank_account_id = ?`, id2); err != nil {
		t.Fatal(err)
	}
	h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
	h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET wf_account_id = 'wf-cash2' WHERE bank_account_id = ?`, id2); err != nil {
		t.Fatal(err)
	}
	tu.TransfersLink = true
	h.e.SetTuning(tu)
	rep := h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
	if h.wf.Converts != 0 || transfersOf(rep).Skipped != 1 {
		t.Fatalf("converts %d, report %+v", h.wf.Converts, transfersOf(rep))
	}
}

// A side Wealthfolio could not be read is not "changed": it is counted as
// one to retry, and the next run converts the pair.
func TestTransferRetriedWhenWealthfolioCannotBeRead(t *testing.T) {
	t.Parallel()
	h, id1, id2 := transferHarness(t)
	h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
	h.wf.FailGet = true
	rep := h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if tr := transfersOf(rep); tr.Retry != 1 || tr.Skipped != 0 || h.wf.Converts != 0 {
		t.Fatalf("report %+v, converts %d", tr, h.wf.Converts)
	}
	h.wf.FailGet = false
	h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if h.wf.Converts != 1 {
		t.Fatalf("not converted once readable (converts=%d)", h.wf.Converts)
	}
}

func TestTransferSkippedWhenAWealthfolioRowChanged(t *testing.T) {
	t.Parallel()
	cases := map[string]func(h *harness, actID string){
		"edited by the user": func(h *harness, actID string) { userEdit(h.wf, actID, "mine") },
		"deleted": func(h *harness, actID string) {
			h.wf.Remove(actID)
		},
		"already linked": func(h *harness, actID string) {
			h.wf.Modify(actID, func(a *wffake.Activity) { g := "other"; a.SourceGroupID = &g })
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			h, id1, id2 := transferHarness(t)
			h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
			change(h, *onlyEntry(t, h, id1).WfActivityID)
			rep := h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
			if h.wf.Converts != 0 || transfersOf(rep).Skipped != 1 || onlyEntry(t, h, id2).TransferLinkedAt != nil {
				t.Fatalf("converts %d, report %+v", h.wf.Converts, rep.Transfers)
			}
		})
	}
}

func TestTransferRefusedByWealthfolioRaisesOneIssue(t *testing.T) {
	t.Parallel()
	h, id1, id2 := transferHarness(t)
	h.wf.FailConvert = true
	h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
	rep := h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if transfersOf(rep).Failed != 1 || rep.Status != StatusOK {
		t.Fatalf("status %s, report %+v", rep.Status, rep.Transfers)
	}
	issues := func() int {
		is, _ := h.e.Store.Q.ListOpenIssues(h.ctx)
		n := 0
		for _, i := range is {
			if i.Kind == "transfer_link" {
				n++
				if i.DetailJson != nil && containsAny(*i.DetailJson, "40", "VIR") {
					t.Errorf("issue detail holds transaction data: %s", *i.DetailJson)
				}
			}
		}
		return n
	}
	if issues() != 1 || onlyEntry(t, h, id1).TransferLinkedAt != nil {
		t.Fatalf("issues %d", issues())
	}
	if is, _ := h.e.Store.Q.ListOpenIssues(h.ctx); is[0].DetailJson == nil || !strings.Contains(*is[0].DetailJson, "hide this issue to try again on the next sync") {
		t.Errorf("issue does not say how to retry: %v", is[0].DetailJson)
	}
	// While the issue is open the pair is not retried.
	rep = h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if transfersOf(rep).Failed != 0 || issues() != 1 {
		t.Fatalf("retried: %+v, issues %d", rep.Transfers, issues())
	}
}

func TestTransferNotConvertedOnDryRunOrOldWealthfolio(t *testing.T) {
	t.Parallel()
	h, id1, id2 := transferHarness(t)
	h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
	h.wf.Version = "3.13.0"
	rep := h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if h.wf.Converts != 0 || rep.Transfers == nil || !rep.Transfers.Unsupported {
		t.Fatalf("old Wealthfolio: converts %d, report %+v", h.wf.Converts, rep.Transfers)
	}
	h.wf.Version = ""
	h.bank.pages = [][]eb.Transaction{{btx("I1", "2026-11-14", "40", "CRDT", "VIR from main")}}
	if _, err := h.e.Run(h.ctx, Trigger{Name: "preview", PSU: present.PSU, DryRun: true, Only: []int64{id2}}); err != nil {
		t.Fatal(err)
	}
	if h.wf.Converts != 0 {
		t.Fatal("a dry run converted")
	}
}

func containsAny(s string, subs ...string) bool {
	for _, x := range subs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

// convertedPair imports and converts one transfer, returning the harness and
// the two bank accounts.
func convertedPair(t *testing.T) (*harness, int64, int64) {
	t.Helper()
	h, id1, id2 := transferHarness(t)
	h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
	h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if h.wf.Converts != 1 {
		t.Fatalf("setup: converts %d", h.wf.Converts)
	}
	return h, id1, id2
}

// Taking the bank's version of a changed transfer keeps it a transfer:
// Wealthfolio refuses to retype a linked row.
func TestAcceptingTheBankVersionKeepsTheTransferType(t *testing.T) {
	t.Parallel()
	for name, tx := range map[string]eb.Transaction{
		"amount": btx("O1", "2026-11-14", "-45", "DBIT", "VIR to joint"),
	} {
		t.Run(name, func(t *testing.T) {
			h, id1, _ := convertedPair(t)
			h.runOnly(t, id1, tx)
			en := onlyEntry(t, h, id1)
			if en.State != StateConflict {
				t.Fatalf("state %s", en.State)
			}
			if err := h.e.Resolve(h.ctx, en.ID, ResolveAccept, 0); err != nil {
				t.Fatalf("accept: %v", err)
			}
			act := h.wf.Get(*en.WfActivityID)
			if act.ActivityType != wf.TypeTransferOut || act.SourceGroupID == nil {
				t.Fatalf("activity %+v", act)
			}
			if en := onlyEntry(t, h, id1); en.TransferLinkedAt == nil || en.State != StateWritten {
				t.Fatalf("entry after accept %+v", en)
			}
		})
	}
}

func TestRebuildRestoresConvertedTransfers(t *testing.T) {
	t.Parallel()
	h, id1, id2 := convertedPair(t)
	if _, err := h.e.Store.DB.Exec(`DELETE FROM ledger_aliases; DELETE FROM ledger_entries;`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{id1, id2} {
		if _, err := h.e.RebuildLedger(h.ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	out, in := onlyEntry(t, h, id1), onlyEntry(t, h, id2)
	if out.Direction != "DBIT" || in.Direction != "CRDT" || out.TransferLinkedAt == nil || in.TransferLinkedAt == nil {
		t.Fatalf("rebuilt out %+v in %+v", out, in)
	}
}

func TestRecordFromTransferActivityWithoutDirection(t *testing.T) {
	t.Parallel()
	src, sys, amt := "eb:x:R1", "ENABLE_BANKING", "40"
	row := wf.ActivityDetails{ID: "a", ActivityType: wf.TypeTransferOut, Status: wf.StatusPosted, Date: "2026-11-15T00:00:00+00:00",
		Amount: &amt, Currency: "EUR", SourceRecordID: &src, SourceSystem: &sys,
		Metadata: map[string]any{"enableBanking": map[string]any{"fingerprint": "f"}}}
	r, _, err := recordFromActivity("R1", row, nil)
	if err != nil || r.Direction != "DBIT" {
		t.Fatalf("record %+v, %v", r, err)
	}
}

// A pair already converted in Wealthfolio (e.g. the local record failed) is
// recorded instead of skipped forever.
func TestAlreadyConvertedPairIsRecorded(t *testing.T) {
	t.Parallel()
	h, id1, id2 := transferHarness(t)
	tu := h.e.TuningNow()
	tu.TransfersLink = false
	h.e.SetTuning(tu)
	h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
	h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if _, err := h.e.W.ConvertTransfer(h.ctx, *onlyEntry(t, h, id1).WfActivityID, *onlyEntry(t, h, id2).WfActivityID, "wf-cash", "wf-cash2"); err != nil {
		t.Fatal(err)
	}
	tu.TransfersLink = true
	h.e.SetTuning(tu)
	rep := h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	out, in := onlyEntry(t, h, id1), onlyEntry(t, h, id2)
	if touched, _, _ := h.e.W.Touched(h.ctx, *out.WfActivityID); transfersOf(rep).Linked != 1 || transfersOf(rep).Skipped != 0 ||
		out.TransferLinkedAt == nil || in.TransferLinkedAt == nil || touched {
		t.Fatalf("report %+v, out %+v", rep.Transfers, out)
	}
}

// Rebuilt entries keep their age: a transaction imported before linking was
// turned on stays out of it after a rebuild.
func TestRebuiltEntriesBeforeTheStartAreNotConverted(t *testing.T) {
	t.Parallel()
	h, id1, id2 := transferHarness(t)
	tu := h.e.TuningNow()
	tu.TransfersLink = false
	h.e.SetTuning(tu)
	h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
	h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if _, err := h.e.Store.DB.Exec(`DELETE FROM ledger_aliases; DELETE FROM ledger_entries;`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{id1, id2} {
		if _, err := h.e.RebuildLedger(h.ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	// Rebuilt records carry no description; a later refresh may restore it.
	if _, err := h.e.Store.DB.Exec(`UPDATE ledger_entries SET record_json = json_set(record_json, '$.remittance', json_array('VIR x'))`); err != nil {
		t.Fatal(err)
	}
	tu.TransfersLink, tu.TransfersSince = true, "2026-11-16T00:00:00Z"
	h.e.SetTuning(tu)
	h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if h.wf.Converts != 0 {
		t.Fatal("a rebuilt pair from before the start was converted")
	}
}

func TestConversionErrorTextIsNotLogged(t *testing.T) {
	t.Parallel()
	h, id1, id2 := transferHarness(t)
	var logs strings.Builder
	h.e.Log = slog.New(slog.NewTextHandler(&logs, nil))
	h.wf.FailConvert = true
	h.wf.FailMessage = "cannot convert VIR from main 40.00"
	h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
	h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if h.wf.Converts != 0 || !strings.Contains(logs.String(), "convert transfer") || strings.Contains(logs.String(), "from main") {
		t.Fatalf("log:\n%s", logs.String())
	}
}

// A competing side may be dated up to the window after the pair, so a pair
// read today waits until those days are read too: a deposit on a third
// account dated the next day then makes the withdrawal ambiguous.
func TestPairWaitsForCompetitorsDatedLater(t *testing.T) {
	t.Parallel()
	h, id1, id2 := transferHarness(t)
	if _, err := h.e.Store.DB.Exec(`INSERT INTO bank_accounts (id, identification_hash, currency) VALUES (3, 'hash-3', 'EUR');
		INSERT INTO bank_account_sources (bank_account_id, session_id, account_uid) VALUES (3, 'sess', 'uid-3');
		INSERT INTO mappings (bank_account_id, wf_profile_id, wf_account_id, wf_account_type, currency, start_date, enabled, created_at, updated_at)
		VALUES (3, 'p1', 'wf-cash3', 'CASH', 'EUR', '2026-10-01', 1, 't', 't')`); err != nil {
		t.Fatal(err)
	}
	h.runOnly(t, 3)
	h.runOnly(t, id1, btx("O1", "2026-11-17", "-40", "DBIT", "VIR to savings"))
	h.runOnly(t, id2, btx("I1", "2026-11-17", "40", "CRDT", "VIR unrelated"))
	if h.wf.Converts != 0 {
		t.Fatal("converted before the days a competitor may be dated were read")
	}
	*h.now = h.now.AddDate(0, 0, 1)
	h.runOnly(t, 3, btx("C1", "2026-11-18", "40", "CRDT", "VIR from main"))
	*h.now = h.now.AddDate(0, 0, 3)
	h.runOnly(t, id1, btx("O1", "2026-11-17", "-40", "DBIT", "VIR to savings"))
	h.runOnly(t, id2, btx("I1", "2026-11-17", "40", "CRDT", "VIR unrelated"))
	h.runOnly(t, 3, btx("C1", "2026-11-18", "40", "CRDT", "VIR from main"))
	if h.wf.Converts != 0 {
		t.Fatalf("converted an ambiguous withdrawal (converts=%d)", h.wf.Converts)
	}
}

// Another cash account of the profile that has not been read yet may hold a
// competing side: the pair waits for it.
func TestPairWaitsForAnUnreadAccount(t *testing.T) {
	t.Parallel()
	h, id1, id2 := transferHarness(t)
	if _, err := h.e.Store.DB.Exec(`INSERT INTO bank_accounts (id, identification_hash, currency) VALUES (3, 'hash-3', 'EUR');
		INSERT INTO mappings (bank_account_id, wf_profile_id, wf_account_id, wf_account_type, currency, start_date, enabled, created_at, updated_at)
		VALUES (3, 'p1', 'wf-cash3', 'CASH', 'EUR', '2026-10-01', 1, 't', 't')`); err != nil {
		t.Fatal(err)
	}
	h.runOnly(t, id1, btx("O1", "2026-11-14", "-40", "DBIT", "VIR to joint"))
	h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if h.wf.Converts != 0 {
		t.Fatal("converted while a cash account of the profile was never read")
	}
	if _, err := h.e.Store.DB.Exec(`INSERT INTO fetch_coverage (bank_account_id, run_id, date_from, date_to, complete, pages, attended)
		VALUES (3, 1, '2026-10-01', '2026-11-17', 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	h.runOnly(t, id2, btx("I1", "2026-11-14", "40", "CRDT", "VIR from main"))
	if h.wf.Converts != 1 {
		t.Fatalf("converts %d after every account was read", h.wf.Converts)
	}
}
