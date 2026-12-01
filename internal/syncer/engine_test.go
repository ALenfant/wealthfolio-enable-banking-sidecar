package syncer

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfwrite"
)

const testAppID = "6f1c2d3e-0000-4000-8000-000000000001"

// --- fake Enable Banking --------------------------------------------------------

type fakeBank struct {
	mu         sync.Mutex
	pages      [][]eb.Transaction // served in order via continuation keys
	requests   int
	lastQ      string
	status     int    // non-zero → error response
	errCode    string // EB error code
	balances   []eb.Balance
	psuSeen    []bool // per transactions request: were PSU headers sent?
	psuFail    string // error code returned when PSU headers are sent
	periodFail string // error code returned when date_from is before this date
	failFrom   int    // with status: pages before this index are served normally
	balStatus  int    // non-zero → error response on /balances
	balCode    string
}

func (f *fakeBank) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	if strings.HasSuffix(r.URL.Path, "/balances") {
		if f.balStatus != 0 {
			w.WriteHeader(f.balStatus)
			fmt.Fprintf(w, `{"message":"x","error":%q}`, f.balCode)
			return
		}
		if f.balances == nil {
			w.WriteHeader(500)
			fmt.Fprint(w, `{"message":"no balances","error":"ASPSP_ERROR"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"balances": f.balances})
		return
	}
	f.lastQ = r.URL.RawQuery
	withPSU := r.Header.Get("Psu-Ip-Address") != ""
	f.psuSeen = append(f.psuSeen, withPSU)
	if f.psuFail != "" && withPSU {
		w.WriteHeader(422)
		fmt.Fprintf(w, `{"message":"x","error":%q}`, f.psuFail)
		return
	}
	if f.periodFail != "" && r.URL.Query().Get("date_from") < f.periodFail && r.URL.Query().Get("continuation_key") == "" {
		w.WriteHeader(422)
		fmt.Fprint(w, `{"message":"x","error":"WRONG_TRANSACTIONS_PERIOD"}`)
		return
	}
	idx := 0
	if k := r.URL.Query().Get("continuation_key"); k != "" {
		fmt.Sscanf(k, "k%d", &idx)
	}
	if f.status != 0 && idx >= f.failFrom {
		w.WriteHeader(f.status)
		fmt.Fprintf(w, `{"message":"x","error":%q}`, f.errCode)
		return
	}
	resp := map[string]any{"transactions": []eb.Transaction{}}
	if idx < len(f.pages) {
		resp["transactions"] = f.pages[idx]
	}
	if idx+1 < len(f.pages) {
		resp["continuation_key"] = fmt.Sprintf("k%d", idx+1)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// userEdit changes an activity's notes as a user would in Wealthfolio.
func userEdit(f *wffake.Server, id, notes string) {
	f.UserEdit(id, wffake.Edit{Notes: wffake.S(notes)})
}

// --- harness ---------------------------------------------------------------------

type harness struct {
	e    *Engine
	bank *fakeBank
	// wf is the simulated Wealthfolio, nil on a real one; srv is either.
	wf  *wffake.Server
	srv wfServer
	// cash and cash2 are the Wealthfolio accounts a test may map.
	cash, cash2 string
	now         *time.Time
	ctx         context.Context
}

func setup(t *testing.T, wfAccountType, wfAccountID, currency string) *harness {
	t.Helper()
	return setupOn(t, simulated, wfAccountType, wfAccountID, currency)
}

// setupOn maps one bank account to a Wealthfolio account of the backend:
// wfAccountID, or the backend's first cash account when it is "".
func setupOn(t *testing.T, b wfBackend, wfAccountType, wfAccountID, currency string) *harness {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	bank := &fakeBank{}
	bankSrv := httptest.NewServer(http.HandlerFunc(bank.handler))
	t.Cleanup(bankSrv.Close)
	srv, fw, opts, accounts := b.open(t)
	if wfAccountID == "" {
		wfAccountID = accounts[0]
	}

	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	ebc, _ := eb.New(eb.Options{AppID: testAppID, PrivateKey: key, BaseURL: bankSrv.URL})
	wfc, w, _ := wfwrite.Open(opts, st)
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	w.Now = func() time.Time { return now }
	e := &Engine{Store: st, WF: wfc, W: w, EB: eb.NewRegistry(map[string]*eb.Client{testAppID: ebc}), Tuning: Tuning{OverscanDays: 10,
		MatchWindowDays: 7, VanishAfterDays: 10},
		Now: func() time.Time { return now }, Log: slog.New(slog.DiscardHandler)}

	q := st.Q
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(q.UpsertSession(ctx, db.UpsertSessionParams{SessionID: "sess", AppID: testAppID, AspspName: "Mock ASPSP",
		AspspCountry: "FI", Status: eb.SessionAuthorized, ValidUntil: "2027-05-01T00:00:00Z"}))
	id, err := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "hash-1", Currency: currency})
	must(err)
	must(q.UpsertBankAccountSource(ctx, db.UpsertBankAccountSourceParams{BankAccountID: id, SessionID: "sess", AccountUid: store.Str("uid-1")}))
	profile := "p1"
	if b.real {
		profile = "" // the server's default profile
	}
	must(q.UpsertMapping(ctx, db.UpsertMappingParams{BankAccountID: id, WfProfileID: &profile, WfAccountID: wfAccountID,
		WfAccountType: wfAccountType, Currency: currency, StartDate: "2026-10-01", ImportPending: 0, Enabled: 1,
		Now: "2026-11-17T00:00:00Z"}))
	return &harness{e: e, bank: bank, wf: fw, srv: srv, cash: accounts[0], cash2: accounts[1], now: &now, ctx: ctx}
}

// attended is a user-present Sync now; first imports skip the preview in these tests.
var attended = Trigger{Name: "manual", PSU: eb.PSUHeaders{"Psu-Ip-Address": "203.0.113.5"}, SkipPreview: true}
var scheduled = Trigger{Name: "schedule"}

func btx(ref, date, amount, dir, remit string) eb.Transaction {
	return eb.Transaction{EntryReference: ref, TransactionAmount: eb.Amount{Currency: "EUR", Amount: amount},
		CreditDebitIndicator: dir, Status: "BOOK", BookingDate: date, RemittanceInformation: []string{remit}}
}

func (h *harness) run(t *testing.T, trig Trigger) AccountReport {
	t.Helper()
	rep, err := h.e.Run(h.ctx, trig)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(rep.Accounts) != 1 {
		t.Fatalf("accounts = %+v", rep.Accounts)
	}
	return rep.Accounts[0]
}

// --- tests -----------------------------------------------------------------------

func TestBackfillThenIdempotentRerun(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{
		{btx("E1", "2026-10-05", "1000.00", "CRDT", "salary"), btx("E2", "2026-10-06", "-42.50", "DBIT", "groceries")},
		{{TransactionAmount: eb.Amount{Currency: "EUR", Amount: "-5"}, CreditDebitIndicator: "DBIT", Status: "PDNG", TransactionDate: "2026-11-16"}},
	}
	// Scheduled runs never start a backfill.
	if ar := h.run(t, scheduled); ar.Status != StatusSkipped || ar.Reason != "backfill" {
		t.Fatalf("scheduled before backfill: %+v", ar)
	}
	ar := h.run(t, attended)
	if ar.Status != StatusOK || ar.Created != 2 || ar.Pages != 2 || !ar.Backfill || ar.Skipped["unsupported_status"] != 1 {
		t.Fatalf("backfill report: %+v", ar)
	}
	if !strings.Contains(h.bank.lastQ, "transaction_status=BOOK") || !strings.Contains(h.bank.lastQ, "date_from=2026-10-01") {
		t.Errorf("query = %s", h.bank.lastQ)
	}
	types := map[string]bool{}
	for _, a := range h.wf.All() {
		types[a.ActivityType+" "+*a.Amount] = true
	}
	if !types["DEPOSIT 1000"] || !types["WITHDRAWAL 42.5"] {
		t.Errorf("activities = %v", types)
	}
	if ar.Checkpoint != "2026-11-17" {
		t.Errorf("checkpoint = %s", ar.Checkpoint)
	}

	// Re-run (scheduled, incremental window): nothing new.
	*h.now = h.now.Add(12 * time.Hour)
	ar = h.run(t, scheduled)
	// The fake bank ignores date filters: rows before the window are dropped.
	if ar.Status != StatusOK || ar.Created != 0 || ar.Skipped["outside_window"] != 2 || ar.Backfill {
		t.Fatalf("rerun: %+v", ar)
	}
	// Incremental window: checkpoint − overscan (10 days).
	if ar.Window[0] != "2026-11-07" {
		t.Errorf("incremental window = %v", ar.Window)
	}
	if h.wf.Creates != 2 {
		t.Fatalf("creates = %d", h.wf.Creates)
	}
}

func TestExistingKeyIsConfirmedNotDuplicated(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-10-05", "10", "CRDT", "x")}}
	h.run(t, attended)
	// Lose the ledger (e.g. new database): the key is found in Wealthfolio.
	if _, err := h.e.Store.DB.Exec(`DELETE FROM ledger_entries`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET backfill_done_at = NULL`); err != nil {
		t.Fatal(err)
	}
	ar := h.run(t, attended)
	if ar.Created != 0 || ar.Confirmed != 1 || h.wf.Creates != 1 {
		t.Fatalf("report %+v creates %d", ar, h.wf.Creates)
	}
}

func TestDeletedInWealthfolioIsNotRecreated(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "10", "CRDT", "keep"), btx("E2", "2026-11-11", "-3", "DBIT", "remove-me")}}
	h.run(t, attended)
	h.wf.DeleteByComment("remove-me")
	ar := h.run(t, attended)
	if ar.DeletedInWF != 1 || ar.Created != 0 || h.wf.Creates != 2 {
		t.Fatalf("report %+v creates %d", ar, h.wf.Creates)
	}
}

func TestInvalidRowPinsCheckpointAndIsRetried(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	usd := btx("U1", "2026-11-05", "-7", "DBIT", "usd")
	usd.TransactionAmount.Currency = "USD"
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-01", "10", "CRDT", "ok"), usd}}
	ar := h.run(t, attended)
	if ar.Invalid != 1 || ar.Created != 1 || ar.Status != StatusPartial || ar.Checkpoint != "2026-11-04" {
		t.Fatalf("report %+v", ar)
	}
	issues, _ := h.e.Store.Q.ListOpenIssues(h.ctx)
	// Second run: still invalid, still pinned, no duplicate issue.
	*h.now = h.now.Add(time.Hour)
	ar = h.run(t, attended)
	if ar.Invalid != 1 || ar.Checkpoint != "2026-11-04" {
		t.Fatalf("rerun %+v", ar)
	}
	issues2, _ := h.e.Store.Q.ListOpenIssues(h.ctx)
	if len(issues) != 1 || len(issues2) != 1 {
		t.Fatalf("issues %d → %d", len(issues), len(issues2))
	}
}

func TestBankChangesEconomicsIsConflict(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "-10", "DBIT", "x")}}
	h.run(t, attended)
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "-12", "DBIT", "x")}}
	ar := h.run(t, attended)
	if ar.Conflicts != 1 || ar.Created != 0 || ar.Status != StatusPartial {
		t.Fatalf("report %+v", ar)
	}
	if *h.wf.Get("act1").Amount != "10" {
		t.Fatal("existing activity must not be overwritten")
	}
}

func TestCreditCardMapping(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCreditCard, "wf-card", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("C1", "2026-11-10", "-120", "DBIT", "charge"), btx("C2", "2026-11-11", "20", "CRDT", "refund")}}
	ar := h.run(t, attended)
	if ar.Created != 2 || ar.WriteFailed != 0 {
		t.Fatalf("report %+v", ar)
	}
	got := map[string]bool{}
	for _, a := range h.wf.All() {
		got[a.ActivityType] = true
	}
	if !got[wf.TypeWithdrawal] || !got[wf.TypeCredit] || got[wf.TypeDeposit] {
		t.Fatalf("types %v", got)
	}
}

func TestExpiredSessionMarksConsent(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	h.bank.status, h.bank.errCode = 401, "EXPIRED_SESSION"
	ar := h.run(t, attended)
	if ar.Status != StatusSkipped || ar.Reason != "consent" {
		t.Fatalf("report %+v", ar)
	}
	s, _ := h.e.Store.Q.GetSession(h.ctx, "sess")
	if s.Status != eb.SessionExpired {
		t.Fatalf("session status %s", s.Status)
	}
	// Next run skips without calling the bank.
	h.bank.status = 0
	before := h.bank.requests
	if ar := h.run(t, attended); ar.Reason != "consent" || h.bank.requests != before {
		t.Fatalf("report %+v", ar)
	}
}

func TestRunLeasePreventsOverlap(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	q := h.e.Store.Q
	_ = q.EnsureRunLeaseRow(h.ctx)
	if _, err := q.AcquireRunLease(h.ctx, db.AcquireRunLeaseParams{Holder: store.Str("other"),
		ExpiresAt: store.Str(ts(h.now.Add(time.Minute))), Now: store.Str(ts(*h.now))}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.Run(h.ctx, attended); err != ErrAlreadyRunning {
		t.Fatalf("expected ErrAlreadyRunning, got %v", err)
	}
}

// Regression: a reused entry_reference (standing order) must not drop rows.
func TestReusedEntryReferenceImportsEveryOccurrence(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{
		btx("SO-1", "2026-10-31", "-1500", "DBIT", "rent"),
		btx("SO-1", "2026-10-15", "-1500", "DBIT", "rent"),
		btx("SO-1", "2026-10-31", "-1500", "DBIT", "rent"), // same day too
	}}
	ar := h.run(t, attended)
	if ar.Created != 3 || len(ar.Skipped) != 0 {
		t.Fatalf("report %+v", ar)
	}
	*h.now = h.now.Add(time.Hour)
	if ar := h.run(t, attended); ar.Created != 0 || h.wf.Creates != 3 {
		t.Fatalf("rerun %+v creates %d", ar, h.wf.Creates)
	}
}

func TestRateLimitBackoff(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	h.run(t, attended) // backfill

	h.bank.status, h.bank.errCode = 429, "ASPSP_RATE_LIMIT_EXCEEDED"
	if ar := h.run(t, scheduled); ar.Reason != "rate_limited" {
		t.Fatalf("report %+v", ar)
	}
	h.bank.status = 0
	before := h.bank.requests
	*h.now = h.now.Add(5 * time.Hour)
	if ar := h.run(t, scheduled); ar.Reason != "backoff" || h.bank.requests != before {
		t.Fatalf("expected back-off skip, report %+v", ar)
	}
	// A user-present run is not held back.
	if ar := h.run(t, attended); ar.Status != StatusOK {
		t.Fatalf("attended %+v", ar)
	}
	// Success clears the back-off.
	if _, err := h.e.Store.Q.GetBackoff(h.ctx, 1); err == nil {
		t.Fatal("back-off not cleared after success")
	}
}

func TestBankErrorBackoffEscalates(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	h.run(t, attended)
	h.bank.status, h.bank.errCode = 502, "ASPSP_ERROR"
	want := []time.Duration{time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 4 * time.Hour}
	for i, d := range want {
		ar := h.run(t, scheduled)
		if ar.Status != StatusError {
			t.Fatalf("attempt %d: %+v", i+1, ar)
		}
		bo, err := h.e.Store.Q.GetBackoff(h.ctx, 1)
		if err != nil || bo.Until != ts(h.now.Add(d)) {
			t.Fatalf("attempt %d: back-off %+v, want +%s", i+1, bo, d)
		}
		*h.now = h.now.Add(d + time.Second) // wait it out
	}
}

// --- pending lifecycle -----------------------------------------------------------------

func ptx(ref, date, amount, cp string) eb.Transaction {
	return eb.Transaction{EntryReference: ref, TransactionAmount: eb.Amount{Currency: "EUR", Amount: amount},
		CreditDebitIndicator: "DBIT", Status: "PDNG", TransactionDate: date, Creditor: &eb.Party{Name: cp}}
}

func btxCP(ref, date, amount, cp string) eb.Transaction {
	t := btx(ref, date, amount, "DBIT", "")
	t.Creditor, t.RemittanceInformation = &eb.Party{Name: cp}, nil
	return t
}

func pendingHarness(t *testing.T) *harness { return pendingHarnessOn(t, simulated) }

func pendingHarnessOn(t *testing.T, b wfBackend) *harness {
	h := setupOn(t, b, wf.AccountTypeCash, "", "EUR")
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET import_pending = 1`); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestPendingPromotedInPlace(t *testing.T) {
	t.Parallel()
	h := pendingHarness(t)
	h.bank.pages = [][]eb.Transaction{{ptx("", "2026-11-15", "-12.30", "Cafe")}}
	ar := h.run(t, attended)
	if ar.Created != 1 || h.wf.Get("act1").Status != wf.StatusPending {
		t.Fatalf("pending not created: %+v", ar)
	}
	if strings.Contains(h.bank.lastQ, "transaction_status") {
		t.Errorf("pending import must fetch all statuses, query %s", h.bank.lastQ)
	}
	// Booked under a new id two days later: same activity becomes POSTED.
	*h.now = h.now.Add(48 * time.Hour)
	h.bank.pages = [][]eb.Transaction{{btxCP("ER-77", "2026-11-17", "-12.30", "Cafe")}}
	ar = h.run(t, attended)
	if ar.Promoted != 1 || ar.Created != 0 || h.wf.Creates != 1 {
		t.Fatalf("promotion: %+v creates %d", ar, h.wf.Creates)
	}
	got := h.wf.Get("act1")
	if got.Status != wf.StatusPosted || !strings.HasPrefix(got.Date, "2026-11-17") {
		t.Fatalf("activity after promotion: %+v", got)
	}
	// The booked id is now an alias: the next run changes nothing.
	*h.now = h.now.Add(time.Hour)
	ar = h.run(t, attended)
	if ar.Unchanged != 1 || ar.Created != 0 || ar.Promoted != 0 {
		t.Fatalf("after alias: %+v", ar)
	}
}

func TestVanishedPendingIsVoided(t *testing.T) {
	t.Parallel()
	h := pendingHarness(t)
	h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-15", "-50", "Hotel")}}
	h.run(t, attended)
	h.bank.pages = [][]eb.Transaction{{}}
	*h.now = h.now.Add(24 * time.Hour)
	if ar := h.run(t, attended); ar.Voided != 0 {
		t.Fatalf("voided too early: %+v", ar)
	}
	*h.now = h.now.Add(10 * 24 * time.Hour)
	ar := h.run(t, attended)
	if ar.Voided != 1 || h.wf.Get("act1").Status != wf.StatusVoid {
		t.Fatalf("not voided: %+v %+v", ar, h.wf.Get("act1"))
	}
	// Window kept the pending date: it was covered by the fetch.
	if ar.Window[0] > "2026-11-15" {
		t.Errorf("window %v does not cover the pending row", ar.Window)
	}
}

func TestUserEditedPendingPromotedStatusOnly(t *testing.T) {
	t.Parallel()
	h := pendingHarness(t)
	h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-15", "-50", "Hotel")}}
	h.run(t, attended)
	userEdit(h.wf, "act1", "my own note")
	// Booked with the same reference but a different amount (hotel final bill).
	*h.now = h.now.Add(48 * time.Hour)
	b := btxCP("P1", "2026-11-15", "-57.40", "Hotel")
	b.BookingDate = "2026-11-15"
	h.bank.pages = [][]eb.Transaction{{b}}
	ar := h.run(t, attended)
	got := h.wf.Get("act1")
	if ar.Promoted != 1 || ar.UserEdited != 1 || got.Status != wf.StatusPosted {
		t.Fatalf("report %+v activity %+v", ar, got)
	}
	if *got.Comment != "my own note" || *got.Amount != "50" {
		t.Fatalf("user fields overwritten: %+v", got)
	}
	issues, _ := h.e.Store.Q.ListOpenIssues(h.ctx)
	if len(issues) != 1 || issues[0].Kind != "economics" || issues[0].LedgerEntryID == nil {
		t.Fatalf("issues %+v", issues)
	}
}

func TestStalePendingCopyDoesNotRevertBooked(t *testing.T) {
	t.Parallel()
	h := pendingHarness(t)
	h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-15", "-9", "Bakery")}}
	h.run(t, attended)
	*h.now = h.now.Add(24 * time.Hour)
	// Same response carries the stale pending copy and the booked version.
	h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-15", "-9", "Bakery"), btxCP("B1", "2026-11-16", "-9", "Bakery")}}
	ar := h.run(t, attended)
	if ar.Promoted != 1 || ar.Superseded != 1 || h.wf.Get("act1").Status != wf.StatusPosted || h.wf.Creates != 1 {
		t.Fatalf("report %+v status %s creates %d", ar, h.wf.Get("act1").Status, h.wf.Creates)
	}
}

func TestRebuildLedgerFromWealthfolio(t *testing.T) {
	t.Parallel()
	h := pendingHarness(t)
	h.bank.pages = [][]eb.Transaction{{btxCP("E1", "2026-11-10", "-20", "Shop"), ptx("", "2026-11-15", "-12.30", "Cafe")}}
	h.run(t, attended)
	*h.now = h.now.Add(48 * time.Hour)
	h.bank.pages = [][]eb.Transaction{{btxCP("E1", "2026-11-10", "-20", "Shop"), btxCP("ER-77", "2026-11-17", "-12.30", "Cafe")}}
	if ar := h.run(t, attended); ar.Promoted != 1 {
		t.Fatalf("setup promotion: %+v", ar)
	}

	// Lose the ledger.
	if _, err := h.e.Store.DB.Exec(`DELETE FROM ledger_aliases; DELETE FROM ledger_entries;`); err != nil {
		t.Fatal(err)
	}
	res, err := h.e.RebuildLedger(h.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Found != 2 || res.Added != 2 || res.Aliases != 1 {
		t.Fatalf("rebuild %+v", res)
	}
	// A second rebuild adds nothing.
	if res, _ := h.e.RebuildLedger(h.ctx, 1); res.Added != 0 {
		t.Fatalf("second rebuild %+v", res)
	}
	// Syncing again recognises everything, including the booked alias.
	*h.now = h.now.Add(time.Hour)
	ar := h.run(t, attended)
	if ar.Created != 0 || ar.Unchanged != 2 || ar.Conflicts != 0 || h.wf.Creates != 2 {
		t.Fatalf("after rebuild: %+v creates %d", ar, h.wf.Creates)
	}
}

func TestReconciliation(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	h.e.Tolerance = decimal.RequireFromString("0.01")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-05", "1000", "CRDT", "a"), btx("E2", "2026-11-06", "-42.50", "DBIT", "b")}}
	h.bank.balances = []eb.Balance{
		{BalanceType: "ITAV", BalanceAmount: eb.Amount{Currency: "EUR", Amount: "999"}},
		{BalanceType: "CLBD", BalanceAmount: eb.Amount{Currency: "EUR", Amount: "1200.00"}, ReferenceDate: "2026-11-17"},
	}
	ar := h.run(t, attended)
	if ar.Reconcile != "gap" || ar.GapChanged {
		t.Fatalf("first reconciliation: %+v", ar)
	}
	m, _ := h.e.Store.Q.GetMapping(h.ctx, 1)
	if *m.BankBalance != "1200" || *m.WfBalance != "957.5" || *m.BalanceGap != "242.5" || *m.BankBalanceType != "CLBD" {
		t.Fatalf("mapping balances: bank %v wf %v gap %v", *m.BankBalance, *m.WfBalance, *m.BalanceGap)
	}
	// The first gap is the opening balance to enter manually: no issue.
	if issues, _ := h.e.Store.Q.ListOpenIssues(h.ctx); len(issues) != 0 {
		t.Fatalf("unexpected issues %+v", issues)
	}
	// Same gap again: still no issue.
	*h.now = h.now.Add(time.Hour)
	h.run(t, attended)
	// The gap changes, and is the same on the next sync: issue.
	h.bank.balances[1].BalanceAmount.Amount = "1300.00"
	for i, want := range []bool{false, true} {
		*h.now = h.now.Add(time.Hour)
		ar = h.run(t, attended)
		issues, _ := h.e.Store.Q.ListOpenIssues(h.ctx)
		if ar.GapChanged != want || len(issues) != map[bool]int{false: 0, true: 1}[want] {
			t.Fatalf("gap change, sync %d: %+v issues %+v", i+1, ar, issues)
		}
	}
}

// gapHarness has a first reconciliation done with a gap of 242.5.
func gapHarness(t *testing.T) *harness {
	t.Helper()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	h.e.Tolerance = decimal.RequireFromString("0.01")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-05", "1000", "CRDT", "a"), btx("E2", "2026-11-06", "-42.50", "DBIT", "b")}}
	h.bank.balances = []eb.Balance{{BalanceType: "CLBD", BalanceAmount: eb.Amount{Currency: "EUR", Amount: "1200.00"}, ReferenceDate: "2026-11-17"}}
	h.run(t, attended)
	return h
}

// gapSync syncs with the bank reporting balance.
func gapSync(t *testing.T, h *harness, balance string) AccountReport {
	t.Helper()
	*h.now = h.now.Add(time.Hour)
	h.bank.balances[0].BalanceAmount.Amount = balance
	return h.run(t, attended)
}

// A bank balance that counts a row a day before the row is listed moves
// the gap for one sync only: no issue.
func TestGapBlipLeavesNoIssue(t *testing.T) {
	t.Parallel()
	h := gapHarness(t)
	for _, b := range []string{"1300.00", "1200.00", "1200.00"} {
		if ar := gapSync(t, h, b); ar.GapChanged || len(openIssues(t, h, "balance_gap")) != 0 {
			t.Fatalf("balance %s: %+v", b, ar)
		}
	}
}

// A confirmed change opens an issue, which closes by itself when the gap
// returns to what it was.
func TestGapReturnClosesIssue(t *testing.T) {
	t.Parallel()
	h := gapHarness(t)
	gapSync(t, h, "1300.00")
	gapSync(t, h, "1300.00")
	if len(openIssues(t, h, "balance_gap")) != 1 {
		t.Fatal("confirmed change raised no issue")
	}
	for _, b := range []string{"1200.00", "1200.00"} {
		if ar := gapSync(t, h, b); ar.GapChanged || len(openIssues(t, h, "balance_gap")) != 0 {
			t.Fatalf("balance %s: %+v, issues %d", b, ar, len(openIssues(t, h, "balance_gap")))
		}
	}
}

// A gap back to where a chain of changes started closes every issue of the
// chain, not only the first one.
func TestGapReturnClosesLaterIssues(t *testing.T) {
	t.Parallel()
	h := gapHarness(t)
	for _, b := range []string{"1300.00", "1300.00", "1400.00", "1400.00"} {
		gapSync(t, h, b)
	}
	if n := len(openIssues(t, h, "balance_gap")); n != 2 {
		t.Fatalf("issues after two changes: %d", n)
	}
	if gapSync(t, h, "1200.00"); len(openIssues(t, h, "balance_gap")) != 0 {
		t.Fatalf("issues left open: %d", len(openIssues(t, h, "balance_gap")))
	}
}

// Once the balances agree, earlier gap issues no longer apply.
func TestGapSettledClosesIssues(t *testing.T) {
	t.Parallel()
	h := gapHarness(t)
	gapSync(t, h, "1300.00")
	gapSync(t, h, "1300.00")
	if ar := gapSync(t, h, "957.50"); ar.Reconcile != "ok" || len(openIssues(t, h, "balance_gap")) != 0 {
		t.Fatalf("%+v issues %d", ar, len(openIssues(t, h, "balance_gap")))
	}
}

func TestPickBalanceSigns(t *testing.T) {
	t.Parallel()
	_, amt, ok := pickBalance([]eb.Balance{{BalanceType: "CLBD", CreditDebitIndicator: "DBIT",
		BalanceAmount: eb.Amount{Currency: "EUR", Amount: "120.00"}}}, "EUR")
	if !ok || amt.String() != "-120" {
		t.Fatalf("DBIT balance = %s", amt)
	}
	if _, _, ok := pickBalance([]eb.Balance{{BalanceType: "CLBD", BalanceAmount: eb.Amount{Currency: "USD", Amount: "1"}}}, "EUR"); ok {
		t.Fatal("other-currency balance must be ignored")
	}
}

// heldEntry returns the id of the single conflict-state ledger entry.
func heldEntry(t *testing.T, h *harness) int64 {
	t.Helper()
	var id int64
	if err := h.e.Store.DB.QueryRow(`SELECT id FROM ledger_entries WHERE state = 'conflict'`).Scan(&id); err != nil {
		t.Fatalf("no held entry: %v", err)
	}
	return id
}

func ambiguousSetup(t *testing.T) *harness {
	h := pendingHarness(t)
	h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-12", "-7", "Cafe"), ptx("P2", "2026-11-14", "-7", "Cafe")}}
	h.run(t, attended)
	*h.now = h.now.Add(24 * time.Hour)
	// Booked under a new id, equidistant from both pending rows, which vanished.
	h.bank.pages = [][]eb.Transaction{{btxCP("B1", "2026-11-13", "-7", "Cafe")}}
	if ar := h.run(t, attended); ar.Conflicts != 1 || ar.Created != 0 {
		t.Fatalf("expected an ambiguous conflict: %+v", ar)
	}
	return h
}

func TestResolveMatch(t *testing.T) {
	t.Parallel()
	h := ambiguousSetup(t)
	held := heldEntry(t, h)
	cands, err := h.e.MatchCandidates(h.ctx, held)
	if err != nil || len(cands) != 2 {
		t.Fatalf("candidates %+v %v", cands, err)
	}
	if err := h.e.Resolve(h.ctx, held, ResolveMatch, cands[1].ID); err != nil {
		t.Fatal(err)
	}
	if h.wf.Get(*cands[1].WfActivityID).Status != wf.StatusPosted || h.wf.Get(*cands[0].WfActivityID).Status != wf.StatusPending {
		t.Fatal("wrong row promoted")
	}
	if issues, _ := h.e.Store.Q.ListOpenIssues(h.ctx); len(issues) != 0 {
		t.Fatalf("issue not acknowledged: %+v", issues)
	}
	// Next sync: the booked id is an alias, nothing new.
	*h.now = h.now.Add(time.Hour)
	if ar := h.run(t, attended); ar.Created != 0 || ar.Conflicts != 0 || ar.Unchanged != 1 {
		t.Fatalf("after match: %+v", ar)
	}
}

func TestResolveCreateAsNew(t *testing.T) {
	t.Parallel()
	h := ambiguousSetup(t)
	if err := h.e.Resolve(h.ctx, heldEntry(t, h), ResolveCreate, 0); err != nil {
		t.Fatal(err)
	}
	if h.wf.Creates != 3 {
		t.Fatalf("creates %d", h.wf.Creates)
	}
	*h.now = h.now.Add(time.Hour)
	if ar := h.run(t, attended); ar.Created != 0 || ar.Conflicts != 0 {
		t.Fatalf("after create: %+v", ar)
	}
}

func TestResolveChangedRow(t *testing.T) {
	t.Parallel()
	for _, action := range []string{ResolveAccept, ResolveKeep} {
		t.Run(action, func(t *testing.T) {
			h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
			h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "-10", "DBIT", "x")}}
			h.run(t, attended)
			h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "-12", "DBIT", "x")}}
			h.run(t, attended)
			if err := h.e.Resolve(h.ctx, heldEntry(t, h), action, 0); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{ResolveAccept: "12", ResolveKeep: "10"}[action]
			if got := *h.wf.Get("act1").Amount; got != want {
				t.Fatalf("amount %s, want %s", got, want)
			}
			*h.now = h.now.Add(time.Hour)
			if ar := h.run(t, attended); ar.Conflicts != 0 || ar.Unchanged != 1 {
				t.Fatalf("after %s: %+v", action, ar)
			}
		})
	}
}

func TestResolveSkipReleasesCheckpoint(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	usd := btx("U1", "2026-11-05", "-7", "DBIT", "usd")
	usd.TransactionAmount.Currency = "USD"
	h.bank.pages = [][]eb.Transaction{{usd}}
	if ar := h.run(t, attended); ar.Checkpoint != "2026-11-04" {
		t.Fatalf("not pinned: %+v", ar)
	}
	var id int64
	_ = h.e.Store.DB.QueryRow(`SELECT id FROM ledger_entries WHERE state = 'invalid'`).Scan(&id)
	if err := h.e.Resolve(h.ctx, id, ResolveSkip, 0); err != nil {
		t.Fatal(err)
	}
	*h.now = h.now.Add(time.Hour)
	if ar := h.run(t, attended); ar.Checkpoint != "2026-11-17" || ar.Invalid != 0 {
		t.Fatalf("after skip: %+v", ar)
	}
}

func TestDryRunPreviewAndSkip(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	// A manual activity already in Wealthfolio (no bank id) matching E2.
	amt, typ, date := "42.5", wf.TypeWithdrawal, "2026-11-07T00:00:00+00:00"
	h.wf.Insert(wf.ActivityDetails{ID: "manual1", AccountID: "wf-cash", ActivityType: typ, Status: wf.StatusPosted,
		Date: date, Amount: &amt, Currency: "EUR", UpdatedAt: "m"})
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-05", "1000", "CRDT", "a"), btx("E2", "2026-11-06", "-42.50", "DBIT", "b")}}

	rep, err := h.e.Run(h.ctx, Trigger{Name: "preview", PSU: attended.PSU, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	pv := rep.Accounts[0].Preview
	if pv == nil || len(pv.Creates) != 2 || len(pv.Creates[0].Overlaps) != 0 || len(pv.Creates[1].Overlaps) != 1 {
		t.Fatalf("preview %+v", pv)
	}
	if h.wf.Creates != 0 {
		t.Fatal("dry run wrote to Wealthfolio")
	}
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); m.BackfillDoneAt != nil {
		t.Fatal("dry run marked the backfill done")
	}
	// Exclude the overlapping row, then import.
	if n, err := h.e.SkipRecords(h.ctx, 1, []normalize.Record{pv.Creates[1].Record}); err != nil || n != 1 {
		t.Fatalf("skip: %d %v", n, err)
	}
	ar := h.run(t, attended)
	if ar.Created != 1 || h.wf.Creates != 1 || ar.Unchanged != 1 {
		t.Fatalf("after skip: %+v", ar)
	}
}

func TestWeeklyDeepRead(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	if ar := h.run(t, attended); !ar.Backfill || ar.DeepRead {
		t.Fatalf("backfill %+v", ar) // the backfill counts as a deep read
	}
	// Within the week: incremental window (checkpoint − overscan).
	*h.now = h.now.Add(3 * 24 * time.Hour)
	if ar := h.run(t, scheduled); ar.DeepRead || ar.Window[0] != "2026-11-07" {
		t.Fatalf("expected incremental window, got %+v", ar)
	}
	// A week later: full window (today − 89 days, not before the start date).
	*h.now = h.now.Add(5 * 24 * time.Hour)
	ar := h.run(t, scheduled)
	if !ar.DeepRead || ar.Window[0] != "2026-10-01" || ar.Status != StatusOK {
		t.Fatalf("expected deep read, got %+v", ar)
	}
	// Next run: back to incremental.
	*h.now = h.now.Add(12 * time.Hour)
	if ar := h.run(t, scheduled); ar.DeepRead {
		t.Fatalf("deep read repeated: %+v", ar)
	}
}

func TestScheduledDeepReadImportsLateArrival(t *testing.T) {
	t.Parallel()
	h := setup(t, wf.AccountTypeCash, "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	h.run(t, attended)
	*h.now = h.now.Add(8 * 24 * time.Hour)
	h.bank.pages = [][]eb.Transaction{{}, {}, {}, {}, {btx("LATE", "2026-10-20", "9", "CRDT", "late arrival")}}
	if ar := h.run(t, scheduled); !ar.DeepRead || ar.Created != 1 {
		t.Fatalf("expected the late arrival imported by the deep read, got %+v", ar)
	}
}

func TestDeepReadRetryWindow(t *testing.T) {
	t.Parallel()
	m := db.Mapping{}
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-2 * time.Hour).Format(time.RFC3339)
	old := now.Add(-8 * 24 * time.Hour).Format(time.RFC3339)
	m.DeepReadAt, m.DeepReadAttemptAt = &old, &recent
	if deepReadDue(m, now, false) {
		t.Fatal("an unattended run must wait after a failed attempt")
	}
	if !deepReadDue(m, now, true) {
		t.Fatal("a user-present run may retry immediately")
	}
}

// TestMockASPSPPendingLifecycle replays testdata/mock-aspsp (the snapshots
// also meant for upload to Enable Banking's Mock ASPSP) day by day and checks
// every pending scenario ends where DESIGN.md §9 says.
func TestMockASPSPPendingLifecycle(t *testing.T) {
	t.Parallel()
	h := pendingHarness(t)
	h.e.VanishAfterDays = 1 // compress time: the default is 10 days
	h.e.Tolerance = decimal.Zero
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET start_date = '2026-11-01'`); err != nil {
		t.Fatal(err)
	}
	load := func(name string) ([]eb.Transaction, []eb.Balance) {
		raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "mock-aspsp", name))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Accounts []struct {
				Transactions []eb.Transaction `json:"transactions"`
				Balances     []eb.Balance     `json:"balances"`
			} `json:"accounts"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Accounts[0].Transactions, doc.Accounts[0].Balances
	}
	day := func(name, at string) AccountReport {
		txs, bals := load(name)
		h.bank.pages, h.bank.balances = [][]eb.Transaction{txs}, bals
		*h.now, _ = time.Parse(time.RFC3339, at)
		return h.run(t, attended)
	}
	r1 := day("1-day1.json", "2026-11-17T20:00:00Z")
	r2 := day("2-day2.json", "2026-11-18T20:00:00Z")
	r3 := day("3-day3.json", "2026-11-19T20:00:00Z")
	r4 := day("3-day3.json", "2026-11-20T20:00:00Z")
	t.Logf("day1 %+v", r1)
	t.Logf("day2 created %d promoted %d pending-upd %d", r2.Created, r2.Promoted, r2.PendingUpd)
	t.Logf("day3 created %d promoted %d voided %d", r3.Created, r3.Promoted, r3.Voided)
	t.Logf("day4 voided %d", r4.Voided)

	if r1.Created != 7 || r2.Created != 1 || r2.Promoted != 2 || r2.PendingUpd != 1 || r3.Created != 1 || r3.Promoted != 1 {
		t.Fatalf("unexpected run counts: day1 %+v day2 %+v day3 %+v", r1, r2, r3)
	}
	// Final state, by counterparty.
	state := map[string]string{}
	amounts := map[string]string{}
	for _, a := range h.wf.All() {
		cp := strings.SplitN(*a.Comment, " · ", 2)[0]
		if cp == "Hotel Aurora" && *a.Amount == "172.4" {
			cp = "Hotel Aurora (final)"
		}
		state[cp], amounts[cp] = a.Status, *a.Amount
	}
	want := map[string]string{
		"ACME Payroll": "POSTED", "Landlord": "POSTED",
		"Cafe Lumiere":         "POSTED",  // A: pending, then booked under a new reference (paired)
		"Hotel Aurora":         "VOID",    // B: pre-auth replaced by a different final amount
		"Hotel Aurora (final)": "POSTED",  //    the final bill is a new activity
		"StreamFlix":           "VOID",    // C: cancelled pending
		"Fuel Station 12":      "POSTED",  // D: amount adjusted while pending, then booked
		"Friend":               "POSTED",  // E: booked with the same reference
		"Bakery Soleil":        "PENDING", // F: still pending
	}
	if h.wf.Len() != 9 {
		t.Errorf("activities = %d, want 9: %v", h.wf.Len(), state)
	}
	for cp, st := range want {
		if state[cp] != st {
			t.Errorf("%s: status %q, want %q", cp, state[cp], st)
		}
	}
	if amounts["Fuel Station 12"] != "62.45" {
		t.Errorf("fuel amount %s, want the adjusted 62.45", amounts["Fuel Station 12"])
	}
	// Wealthfolio's balance now equals the bank's (no gap).
	m, _ := h.e.Store.Q.GetMapping(h.ctx, 1)
	if m.BalanceGap == nil || *m.BalanceGap != "0" {
		t.Errorf("balance gap = %v (bank %v, Wealthfolio %v)", deref(m.BalanceGap), deref(m.BankBalance), deref(m.WfBalance))
	}
}

func TestResolveMatchKeepsRecordWhenWealthfolioFails(t *testing.T) {
	t.Parallel()
	h := ambiguousSetup(t)
	held := heldEntry(t, h)
	cands, _ := h.e.MatchCandidates(h.ctx, held)
	h.wf.FailPut = true
	if err := h.e.Resolve(h.ctx, held, ResolveMatch, cands[0].ID); err == nil {
		t.Fatal("expected an error when Wealthfolio refuses the update")
	}
	if heldEntry(t, h) != held {
		t.Fatal("the held record must survive a failed resolution")
	}
	if issues, _ := h.e.Store.Q.ListOpenIssues(h.ctx); len(issues) != 1 {
		t.Fatalf("the issue must stay open, got %d", len(issues))
	}
	h.wf.FailPut = false
	if err := h.e.Resolve(h.ctx, held, ResolveMatch, cands[0].ID); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

// Forgetting an account's history starts it over: its next first gap is a
// new opening balance, not a change.
func TestGapAfterForgetIsAnOpeningAgain(t *testing.T) {
	t.Parallel()
	h := gapHarness(t)
	if err := h.e.ForgetAccount(h.ctx, 1); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if ar := gapSync(t, h, "1300.00"); ar.GapChanged || len(openIssues(t, h, "balance_gap")) != 0 {
			t.Fatalf("%+v", ar)
		}
	}
}

// A Wealthfolio version the contract tests have not verified is synced, with
// a warning on the report and one issue per version.
func TestUnverifiedWealthfolioWarns(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.wf.Version = "3.99.0"
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "-12", "DBIT", "a")}}
	for range 2 {
		rep, err := h.e.Run(h.ctx, attended)
		if err != nil || !rep.WFUnverified || rep.WFVersion != "3.99.0" || rep.Accounts[0].Status != StatusOK {
			t.Fatalf("report %+v %v", rep, err)
		}
		*h.now = h.now.Add(time.Hour)
	}
	if n := len(openIssues(t, h, IssueWFUnverified)); n != 1 {
		t.Fatalf("%d issues", n)
	}
	h.wf.Version = "3.13.1"
	if rep, _ := h.e.Run(h.ctx, attended); rep.WFUnverified {
		t.Fatal("a verified version warns")
	}
}
