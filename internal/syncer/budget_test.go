package syncer

import (
	"testing"
	"time"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

// recordCalls logs n background requests in the last hour.
func recordCalls(t *testing.T, h *harness, n int) {
	t.Helper()
	for range n {
		if err := h.e.Store.Q.InsertAPICall(h.ctx, db.InsertAPICallParams{BankAccountID: 1,
			At: ts(h.now.Add(-time.Hour)), Kind: "transactions"}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScheduledRunIgnoresPastRequestCount(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	h.run(t, attended)
	*h.now = h.now.Add(2 * time.Hour)
	recordCalls(t, h, 10)
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "1", "CRDT", "a"), btx("E2", "2026-11-17", "2", "CRDT", "b")}}
	if ar := h.run(t, scheduled); ar.Status != StatusOK || ar.Created != 1 {
		t.Fatalf("scheduled run after many requests: %+v", ar)
	}
	if unattendedCalls(t, h) < 11 {
		t.Fatal("the run's requests were not recorded")
	}
}

func TestUnattendedPreviewIsNotRefused(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	h.bank.balances = []eb.Balance{{BalanceType: "CLBD", BalanceAmount: eb.Amount{Currency: "EUR", Amount: "1"}, ReferenceDate: "2026-11-17"}}
	recordCalls(t, h, 10)
	rep, err := h.e.Run(h.ctx, Trigger{Name: "preview", DryRun: true})
	if err != nil || rep.Accounts[0].Prefetch == nil || len(rep.Accounts[0].Prefetch.Balances) != 1 {
		t.Fatalf("preview without PSU headers: %+v %v", rep.Accounts[0], err)
	}
}

func TestBalanceReadNotGated(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	h.bank.balances = []eb.Balance{{BalanceType: "CLBD", BalanceAmount: eb.Amount{Currency: "EUR", Amount: "1"}, ReferenceDate: "2026-11-17"}}
	h.run(t, attended)
	*h.now = h.now.Add(2 * time.Hour)
	recordCalls(t, h, 10)
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET bank_balance = NULL`); err != nil {
		t.Fatal(err)
	}
	h.run(t, scheduled)
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); m.BankBalance == nil {
		t.Fatal("balance not read")
	}
}

func TestDueDeepReadAlwaysRuns(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	h.run(t, attended)
	*h.now = h.now.Add(8 * 24 * time.Hour)
	h.bank.pages = [][]eb.Transaction{{}, {}, {}, {}, {btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	if ar := h.run(t, scheduled); ar.Status != StatusOK || !ar.DeepRead || ar.Pages != 5 {
		t.Fatalf("due deep read: %+v", ar)
	}
	if n := len(openIssues(t, h, "deep_read_due")); n != 0 {
		t.Fatalf("deep_read_due issues = %d", n)
	}
}

func TestAttendedDeepReadDoesNotBlockSchedule(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	h.run(t, attended)
	*h.now = h.now.Add(8 * 24 * time.Hour)
	h.bank.pages = [][]eb.Transaction{{}, {}, {}, {}, {btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	if ar := h.run(t, attended); !ar.DeepRead || ar.Pages != 5 {
		t.Fatalf("attended deep read: %+v", ar)
	}
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	for i := range 4 {
		*h.now = h.now.Add(24 * time.Hour)
		if ar := h.run(t, scheduled); ar.Status != StatusOK || ar.DeepRead {
			t.Fatalf("scheduled run %d after an attended deep read: %+v", i+1, ar)
		}
	}
}

// The bank's own limit, hit in the middle of a multi-page read: nothing of
// the partial read is imported and the account waits for the back-off.
func TestRateLimitMidReadImportsNothing(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	h.run(t, attended)
	*h.now = h.now.Add(2 * time.Hour)
	h.bank.pages = [][]eb.Transaction{{btx("E2", "2026-11-16", "2", "CRDT", "b")}, {btx("E3", "2026-11-17", "3", "CRDT", "c")}}
	h.bank.status, h.bank.errCode, h.bank.failFrom = 429, "ASPSP_RATE_LIMIT_EXCEEDED", 1
	creates := h.wf.Creates
	if ar := h.run(t, scheduled); ar.Reason != "rate_limited" || ar.Created != 0 || h.wf.Creates != creates {
		t.Fatalf("rate limit mid-read: %+v", ar)
	}
	h.bank.status = 0
	*h.now = h.now.Add(time.Hour)
	if ar := h.run(t, scheduled); ar.Reason != "backoff" {
		t.Fatalf("within the back-off: %+v", ar)
	}
}

func TestRateLimitedBalanceSetsBackoff(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	h.bank.balStatus, h.bank.balCode = 429, "ASPSP_RATE_LIMIT_EXCEEDED"
	if ar := h.run(t, attended); ar.Status != StatusOK || ar.Created != 1 {
		t.Fatalf("the import itself succeeded: %+v", ar)
	}
	if bo, err := h.e.Store.Q.GetBackoff(h.ctx, 1); err != nil || bo.Reason != "rate_limited" {
		t.Fatalf("no back-off after a rate-limited balance read: %+v %v", bo, err)
	}
	*h.now = h.now.Add(time.Hour)
	if ar := h.run(t, scheduled); ar.Reason != "backoff" {
		t.Fatalf("next scheduled run: %+v", ar)
	}
}

func TestRateLimitedPreviewBalanceSetsBackoff(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "1", "CRDT", "a")}}
	h.bank.balStatus, h.bank.balCode = 429, "ASPSP_RATE_LIMIT_EXCEEDED"
	rep, err := h.e.Run(h.ctx, Trigger{Name: "preview", PSU: present.PSU, DryRun: true})
	if err != nil || rep.Accounts[0].Prefetch == nil || rep.Accounts[0].Prefetch.BalanceErr == "" {
		t.Fatalf("preview %+v %v", rep, err)
	}
	if bo, err := h.e.Store.Q.GetBackoff(h.ctx, 1); err != nil || bo.Reason != "rate_limited" {
		t.Fatalf("no back-off after a rate-limited preview balance: %+v %v", bo, err)
	}
}
