package syncer

import (
	"strings"
	"testing"
	"time"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
)

func unattendedCalls(t *testing.T, h *harness) int {
	t.Helper()
	var n int
	if err := h.e.Store.DB.QueryRow(`SELECT COUNT(*) FROM api_calls WHERE attended = 0`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPSUExcludedBankRunsWithoutHeaders(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.e.PSUExcludedASPSPs = []string{"mock aspsp"} // case-insensitive
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x")}}
	ar := h.run(t, attended)
	if ar.Created != 1 {
		t.Fatalf("%+v", ar)
	}
	for i, sent := range h.bank.psuSeen {
		if sent {
			t.Fatalf("request %d carried PSU headers", i)
		}
	}
	if unattendedCalls(t, h) == 0 {
		t.Fatal("calls without PSU headers must count against the background budget")
	}
}

func TestPSUHeaderRejectionFallsBackUnattended(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.psuFail = "PSU_HEADER_INVALID"
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x")}}
	ar := h.run(t, attended)
	if ar.Status != StatusOK || ar.Created != 1 {
		t.Fatalf("fallback: %+v", ar)
	}
	if len(h.bank.psuSeen) < 2 || !h.bank.psuSeen[0] || h.bank.psuSeen[1] {
		t.Fatalf("requests with PSU headers: %v", h.bank.psuSeen)
	}
	iss := openIssues(t, h, "psu_rejected")
	if len(iss) != 1 || !strings.Contains(*iss[0].DetailJson, "psu_header_excluded_aspsps") {
		t.Fatalf("issues %+v", iss)
	}
}

func TestWrongPeriodClampsToHorizon(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET start_date = '2025-01-01'`); err != nil {
		t.Fatal(err)
	}
	h.bank.periodFail = "2026-08-20" // today (2026-11-17) − 89 days
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x")}}
	ar := h.run(t, attended)
	if ar.Status != StatusOK || ar.Created != 1 || ar.Window[0] != "2026-08-20" {
		t.Fatalf("clamp: %+v", ar)
	}
	if !strings.Contains(h.bank.lastQ, "strategy=default") {
		t.Fatalf("retry query %q", h.bank.lastQ)
	}
	if len(openIssues(t, h, "history_short")) != 1 {
		t.Fatal("history_short issue missing")
	}
}

func TestWrongPeriodPreviewCanBeImported(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET start_date = '2025-01-01'`); err != nil {
		t.Fatal(err)
	}
	h.bank.periodFail = "2026-08-20"
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x")}}
	rep, err := h.e.Run(h.ctx, Trigger{Name: "preview", PSU: present.PSU, DryRun: true})
	if err != nil || rep.Accounts[0].Prefetch == nil {
		t.Fatalf("preview %+v %v", rep, err)
	}
	ar := h.run(t, Trigger{Name: "manual", PSU: present.PSU, Only: []int64{1}, Prefetched: rep.Accounts[0].Prefetch})
	if ar.Status != StatusOK || ar.Created != 1 {
		t.Fatalf("import of a clamped preview: %+v", ar)
	}
}

func TestShortBackfillRaisesIssue(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET start_date = '2025-01-01'`); err != nil {
		t.Fatal(err)
	}
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-09-01", "5", "CRDT", "only 90 days")}}
	ar := h.run(t, attended)
	if ar.Status != StatusOK || ar.Created != 1 {
		t.Fatalf("%+v", ar)
	}
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); m.BackfillDoneAt == nil {
		t.Fatal("backfill not marked done")
	}
	if len(openIssues(t, h, "history_short")) != 1 {
		t.Fatal("history_short issue missing")
	}
}

func TestFullBackfillRaisesNoIssue(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET start_date = '2025-01-01'`); err != nil {
		t.Fatal(err)
	}
	h.bank.pages = [][]eb.Transaction{{btx("E0", "2025-01-03", "5", "CRDT", "old"), btx("E1", "2026-09-01", "5", "CRDT", "new")}}
	h.run(t, attended)
	if n := len(openIssues(t, h, "history_short")); n != 0 {
		t.Fatalf("issues = %d", n)
	}
}

func TestCheckpointBeyondHorizonRaisesIssue(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x")}}
	h.run(t, attended)
	// A long consent lapse: the last checkpoint is now 120 days old.
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET checkpoint_date = '2026-07-20', start_date = '2026-01-01'`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if ar := h.run(t, attended); ar.Status != StatusOK {
			t.Fatalf("%+v", ar)
		}
	}
	iss := openIssues(t, h, "gap_possible")
	if len(iss) != 1 || !strings.Contains(*iss[0].DetailJson, "2026-07-21") {
		t.Fatalf("gap issues %+v", iss)
	}
}

func TestMissingDirectionIsReported(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	odd := btx("E2", "2026-11-11", "7", "", "no indicator")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x"), odd}}
	ar := h.run(t, attended)
	if ar.Created != 1 || ar.Skipped["no_direction"] != 1 {
		t.Fatalf("%+v", ar)
	}
	if len(openIssues(t, h, "no_direction")) != 1 {
		t.Fatal("no_direction issue missing")
	}
}

func TestSkippedRowsRaiseIssue(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	cancelled := btx("E4", "2026-11-12", "-6", "DBIT", "cancelled")
	cancelled.Status = "CNCL"
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x"), btx("E2", "2026-11-11", "1,5", "DBIT", "comma"),
		btx("E3", "", "-2", "DBIT", "no date"), cancelled}}
	h.run(t, attended)
	iss := openIssues(t, h, "skipped_rows")
	if len(iss) != 1 || !strings.Contains(*iss[0].DetailJson, "2 transaction") {
		t.Fatalf("skipped_rows issues %+v", iss)
	}
	*h.now = h.now.Add(24 * time.Hour)
	h.run(t, scheduled)
	if n := len(openIssues(t, h, "skipped_rows")); n != 1 {
		t.Fatalf("issues = %d, want 1 while open", n)
	}
}

func TestCancelledRowsStaySilent(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	cancelled := btx("E4", "2026-11-12", "-6", "DBIT", "cancelled")
	cancelled.Status = "CNCL"
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x"), cancelled}}
	h.run(t, attended)
	if n := len(openIssues(t, h, "skipped_rows")); n != 0 {
		t.Fatalf("issues = %d", n)
	}
}

// BBVA answers an old date_from with an empty list, not an error: a first
// import that returns nothing at all must not be marked done.
func TestEmptyFirstImportStaysPending(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET start_date = '2025-01-01'`); err != nil {
		t.Fatal(err)
	}
	h.bank.pages = [][]eb.Transaction{{}}
	for range 2 {
		if ar := h.run(t, attended); ar.Status != StatusSkipped || ar.Reason != IssueHistoryEmpty || ar.Created != 0 {
			t.Fatalf("empty import: %+v", ar)
		}
	}
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); m.BackfillDoneAt != nil {
		t.Fatal("empty first import marked done")
	}
	iss := openIssues(t, h, IssueHistoryEmpty)
	if len(iss) != 1 || len(openIssues(t, h, "history_short")) != 0 {
		t.Fatalf("issues: empty=%d short=%d", len(iss), len(openIssues(t, h, "history_short")))
	}
	if ar := h.run(t, scheduled); ar.Status != StatusSkipped || ar.Reason != "backfill" {
		t.Fatalf("scheduled run before confirmation: %+v", ar)
	}
	// "This account really has no older transactions."
	if !Confirmable(IssueHistoryEmpty) {
		t.Fatal("history_empty not confirmable")
	}
	if err := h.e.ConfirmIssue(h.ctx, iss[0].ID); err != nil {
		t.Fatal(err)
	}
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); m.BackfillDoneAt == nil {
		t.Fatal("confirmation did not mark the import done")
	}
	*h.now = h.now.Add(12 * time.Hour)
	if ar := h.run(t, scheduled); ar.Status != StatusOK {
		t.Fatalf("scheduled run after confirmation: %+v", ar)
	}
}

func TestEmptyRecentFirstImportIsDone(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{}}
	h.run(t, attended)
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); m.BackfillDoneAt == nil {
		t.Fatal("an empty import inside the 90-day horizon is believable and must be marked done")
	}
	if n := len(openIssues(t, h, IssueHistoryEmpty)); n != 0 {
		t.Fatalf("issues = %d", n)
	}
}

// The first import records what the bank gave, for the Accounts page.
func TestBackfillRecordsHistory(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET start_date = '2025-01-01'`); err != nil {
		t.Fatal(err)
	}
	h.bank.pages = [][]eb.Transaction{{btx("E2", "2026-10-01", "5", "CRDT", "b"), btx("E1", "2026-09-01", "5", "CRDT", "a")}}
	if _, err := h.e.Run(h.ctx, Trigger{Name: "preview", PSU: present.PSU, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); m.HistoryCheckedAt != nil {
		t.Fatal("a preview recorded the history")
	}
	h.run(t, attended)
	m, _ := h.e.Store.Q.GetMapping(h.ctx, 1)
	if deref(m.HistoryRequestedFrom) != "2025-01-01" || deref(m.HistoryEarliest) != "2026-09-01" || m.HistoryCheckedAt == nil {
		t.Fatalf("history %v %v %v", m.HistoryRequestedFrom, m.HistoryEarliest, m.HistoryCheckedAt)
	}
	checked := *m.HistoryCheckedAt
	// Incremental runs leave it alone.
	*h.now = h.now.Add(24 * time.Hour)
	h.run(t, attended)
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); *m.HistoryCheckedAt != checked || deref(m.HistoryEarliest) != "2026-09-01" {
		t.Fatalf("incremental run changed the history: %v %v", *m.HistoryCheckedAt, deref(m.HistoryEarliest))
	}
	if err := h.e.ForgetAccount(h.ctx, 1); err != nil {
		t.Fatal(err)
	}
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); m.HistoryCheckedAt != nil || m.HistoryRequestedFrom != nil {
		t.Fatal("forgetting the account kept its history")
	}
}

func TestEmptyBackfillRecordsNoEarliest(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET start_date = '2025-01-01'`); err != nil {
		t.Fatal(err)
	}
	h.bank.pages = [][]eb.Transaction{{}}
	h.run(t, attended)
	m, _ := h.e.Store.Q.GetMapping(h.ctx, 1)
	if deref(m.HistoryRequestedFrom) != "2025-01-01" || m.HistoryEarliest != nil || m.HistoryCheckedAt == nil {
		t.Fatalf("history %v %v %v", m.HistoryRequestedFrom, m.HistoryEarliest, m.HistoryCheckedAt)
	}
}

func TestClampedBackfillRecordsHorizon(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET start_date = '2025-01-01'`); err != nil {
		t.Fatal(err)
	}
	h.bank.periodFail = "2026-08-20"
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x")}}
	h.run(t, attended)
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); deref(m.HistoryRequestedFrom) != "2025-01-01" || deref(m.HistoryEarliest) != "2026-11-10" {
		t.Fatalf("history %v %v", deref(m.HistoryRequestedFrom), deref(m.HistoryEarliest))
	}
}

// Review follow-ups (Codex): an empty first import pauses the account at once.
func TestEmptyFirstImportPausesAccount(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET start_date = '2025-01-01'`); err != nil {
		t.Fatal(err)
	}
	h.bank.pages = [][]eb.Transaction{{}}
	rep, err := h.e.Run(h.ctx, attended)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != StatusPartial || rep.Accounts[0].Reason != IssueHistoryEmpty {
		t.Fatalf("run %s, account %+v", rep.Status, rep.Accounts[0])
	}
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); m.LastSuccessAt != nil {
		t.Fatal("an empty first import counted as a successful sync")
	}
}

// Rows the bank returned but that could not be read are not "no history".
func TestUnreadableRowsAreNotAnEmptyHistory(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET start_date = '2025-01-01'`); err != nil {
		t.Fatal(err)
	}
	bad := btx("E1", "2025-02-01", "abc", "DBIT", "x")
	h.bank.pages = [][]eb.Transaction{{bad}}
	h.run(t, attended)
	if n := len(openIssues(t, h, IssueHistoryEmpty)); n != 0 {
		t.Fatalf("history_empty raised for unreadable rows (%d)", n)
	}
	if len(openIssues(t, h, "skipped_rows")) != 1 {
		t.Fatal("skipped_rows issue missing")
	}
}
