package syncer

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
)

// Activities entered in Wealthfolio's UI or CSV import are stored at local
// midnight in UTC: in Paris, the 13th is 12T23:00:00Z.

func paris(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func wfActivity(h *harness, id, date, typ, amount string) {
	h.wf.Insert(wf.ActivityDetails{ID: id, AccountID: "wf-cash", ActivityType: typ, Status: wf.StatusPosted,
		Date: date, Amount: &amount, Currency: "EUR", UpdatedAt: "m"})
}

func TestPreviewOverlapsUseLocalDays(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.e.Location = paris(t)
	wfActivity(h, "m1", "2026-11-12T23:00:00Z", wf.TypeWithdrawal, "20") // the 13th
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-15", "-20", "DBIT", "x")}}
	rows := previewRows(t, h)
	if len(rows) != 1 || len(rows[0].Overlaps) != 1 || rows[0].Overlaps[0].Date != "2026-11-13" {
		t.Fatalf("overlaps %+v", rows)
	}
}

func TestBalanceAtUsesLocalDays(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.e.Location = paris(t)
	wfActivity(h, "m1", "2026-11-09T23:00:00Z", wf.TypeDeposit, "100") // the 10th
	wfActivity(h, "m2", "2026-11-15T23:00:00Z", wf.TypeDeposit, "50")  // the 16th
	m, err := h.e.Store.Q.GetMapping(h.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	bal, err := h.e.wfBalanceAt(h.ctx, m, "2026-11-15")
	if err != nil || !bal.Equal(decimal.NewFromInt(100)) {
		t.Fatalf("balance on the 15th = %s, %v; want 100", bal, err)
	}
}

func TestUserEditedDateKeptOnUpdate(t *testing.T) {
	t.Parallel()
	h := pendingHarness(t)
	h.e.Location = paris(t)
	h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-15", "-50", "Hotel")}}
	h.run(t, attended)
	// Moved to the 16th in Wealthfolio, with a note.
	h.wf.UserEdit("act1", wffake.Edit{Notes: wffake.S("my own note"), Date: wffake.S("2026-11-15T23:00:00Z")})
	*h.now = h.now.Add(48 * time.Hour)
	b := btxCP("P1", "2026-11-15", "-50", "Hotel")
	b.BookingDate = "2026-11-15"
	h.bank.pages = [][]eb.Transaction{{b}}
	if ar := h.run(t, attended); ar.Promoted != 1 {
		t.Fatalf("report %+v", ar)
	}
	if got := wf.LocalDay(h.wf.Get("act1").Date, h.e.Location); got != "2026-11-16" {
		t.Fatalf("user's date moved to %s", got)
	}
}

func TestRecordFromActivityUsesLocalDay(t *testing.T) {
	t.Parallel()
	amt := "5"
	r, _, err := recordFromActivity("r:E1:2026-11-16", wf.ActivityDetails{Date: "2026-11-15T23:00:00Z", Amount: &amt,
		Currency: "EUR", ActivityType: wf.TypeDeposit, Status: wf.StatusPosted,
		Metadata: map[string]any{"enableBanking": map[string]any{"fingerprint": "f"}}}, paris(t))
	if err != nil || r.Date != "2026-11-16" {
		t.Fatalf("date %q, %v", r.Date, err)
	}
}

func TestUserEditedDateKeptOnVoid(t *testing.T) {
	t.Parallel()
	h := pendingHarness(t)
	h.e.Location = paris(t)
	h.bank.pages = [][]eb.Transaction{{ptx("P1", "2026-11-15", "-50", "Hotel")}}
	h.run(t, attended)
	h.wf.UserEdit("act1", wffake.Edit{Date: wffake.S("2026-11-15T23:00:00Z")}) // moved to the 16th in Wealthfolio
	h.bank.pages = [][]eb.Transaction{{}}
	*h.now = h.now.Add(24 * time.Hour)
	h.run(t, attended)
	*h.now = h.now.Add(10 * 24 * time.Hour)
	if ar := h.run(t, attended); ar.Voided != 0 || h.wf.Get("act1").Status != wf.StatusPending {
		t.Fatalf("an activity the user edited was voided: %+v", ar)
	}
	if got := wf.LocalDay(h.wf.Get("act1").Date, h.e.Location); got != "2026-11-16" {
		t.Fatalf("date moved to %s", got)
	}
}
