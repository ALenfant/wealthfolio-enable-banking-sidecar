package syncer

import (
	"testing"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

var present = Trigger{Name: "manual", PSU: eb.PSUHeaders{"Psu-Ip-Address": "203.0.113.5"}}

func TestFirstImportRequiresPreview(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x")}}
	ar := h.run(t, present)
	if ar.Status != StatusSkipped || ar.Reason != "preview_required" || h.bank.requests != 0 || h.wf.Creates != 0 {
		t.Fatalf("first import without preview: %+v requests=%d", ar, h.bank.requests)
	}
}

func TestImportFromPreviewUsesStoredFetch(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x"), btx("E2", "2026-11-11", "-3", "DBIT", "y"),
		btx("E3", "2026-11-12", "-4", "DBIT", "z")}}
	rep, err := h.e.Run(h.ctx, Trigger{Name: "preview", PSU: present.PSU, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	pa := rep.Accounts[0]
	if pa.Preview == nil || pa.Prefetch == nil || len(pa.Preview.Creates) != 3 {
		t.Fatalf("preview %+v", pa)
	}
	if _, err := h.e.SkipRecords(h.ctx, 1, []normalize.Record{pa.Preview.Creates[1].Record}); err != nil {
		t.Fatal(err)
	}
	ar := h.run(t, Trigger{Name: "manual", PSU: present.PSU, Only: []int64{1}, Prefetched: pa.Prefetch})
	if ar.Status != StatusOK || ar.Created != 2 || h.wf.Creates != 2 {
		t.Fatalf("import from preview: %+v", ar)
	}
	if h.bank.requests != 3 { // the preview's page and balance, then the balance check; the import fetched nothing
		t.Fatalf("bank requests = %d", h.bank.requests)
	}
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); m.BackfillDoneAt == nil {
		t.Fatal("backfill not marked done")
	}
}

func TestPrefetchRejectedWhenMappingChanged(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x")}}
	rep, _ := h.e.Run(h.ctx, Trigger{Name: "preview", PSU: present.PSU, DryRun: true})
	pf := rep.Accounts[0].Prefetch
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET start_date = '2026-11-11'`); err != nil {
		t.Fatal(err)
	}
	ar := h.run(t, Trigger{Name: "manual", Only: []int64{1}, Prefetched: pf})
	if ar.Status != StatusError || h.wf.Creates != 0 {
		t.Fatalf("stale preview imported: %+v", ar)
	}
}

func TestImportWithoutPreviewBypass(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x")}}
	trig := present
	trig.SkipPreview = true
	if ar := h.run(t, trig); ar.Created != 1 {
		t.Fatalf("bypass: %+v", ar)
	}
}

func manual(h *harness, id, date, amount string) {
	typ := wf.TypeWithdrawal
	h.wf.Insert(wf.ActivityDetails{ID: id, AccountID: "wf-cash", ActivityType: typ, Status: wf.StatusPosted,
		Date: date + "T00:00:00+00:00", Amount: &amount, Currency: "EUR", UpdatedAt: "m"})
}

func previewRows(t *testing.T, h *harness) []PreviewRow {
	t.Helper()
	rep, err := h.e.Run(h.ctx, Trigger{Name: "preview", PSU: present.PSU, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	return rep.Accounts[0].Preview.Creates
}

func TestPreviewPreticksOnlyMutualClosest(t *testing.T) {
	t.Parallel()
	// One manual 20 € row, two bank rows at the same distance: ambiguous.
	h := setup(t, "CASH", "wf-cash", "EUR")
	manual(h, "m1", "2026-11-10", "20")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-09", "-20", "DBIT", "bakery"), btx("E2", "2026-11-11", "-20", "DBIT", "cinema")}}
	for _, r := range previewRows(t, h) {
		if len(r.Overlaps) != 1 || r.Suggested {
			t.Fatalf("tie: %+v", r)
		}
	}
	// Different distances: only the closest bank row is pre-ticked.
	h = setup(t, "CASH", "wf-cash", "EUR")
	manual(h, "m1", "2026-11-10", "20")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-09", "-20", "DBIT", "bakery"), btx("E2", "2026-11-12", "-20", "DBIT", "cinema")}}
	rows := previewRows(t, h)
	if !rows[0].Suggested || rows[1].Suggested {
		t.Fatalf("closest: %+v / %+v", rows[0].Suggested, rows[1].Suggested)
	}
	// Two manual rows and two bank rows, each pair closest to each other.
	h = setup(t, "CASH", "wf-cash", "EUR")
	manual(h, "m1", "2026-11-05", "20")
	manual(h, "m2", "2026-11-10", "20")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-04", "-20", "DBIT", "a"), btx("E2", "2026-11-11", "-20", "DBIT", "b")}}
	for _, r := range previewRows(t, h) {
		if !r.Suggested {
			t.Fatalf("pairs: %+v", r)
		}
	}
}

func TestPrefetchExclusionsOnlyAfterValidation(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x"), btx("E2", "2026-11-11", "-3", "DBIT", "y")}}
	rep, _ := h.e.Run(h.ctx, Trigger{Name: "preview", PSU: present.PSU, DryRun: true})
	pa := rep.Accounts[0]
	excl := []normalize.Record{pa.Preview.Creates[1].Record}
	// The mapping now targets another Wealthfolio account: the preview no longer applies.
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET wf_account_id = 'wf-cash2'`); err != nil {
		t.Fatal(err)
	}
	ar := h.run(t, Trigger{Name: "manual", Only: []int64{1}, Prefetched: pa.Prefetch, Exclude: excl})
	if ar.Status != StatusError || h.wf.Creates != 0 {
		t.Fatalf("preview of another target imported: %+v", ar)
	}
	if n, _ := h.e.Store.Q.CountLedgerEntries(h.ctx, 1); n != 0 {
		t.Fatalf("exclusions recorded although the import was refused: %d", n)
	}
	// Back to the previewed target: exclusions apply with the import.
	if _, err := h.e.Store.DB.Exec(`UPDATE mappings SET wf_account_id = 'wf-cash'`); err != nil {
		t.Fatal(err)
	}
	ar = h.run(t, Trigger{Name: "manual", Only: []int64{1}, Prefetched: pa.Prefetch, Exclude: excl})
	if ar.Status != StatusOK || ar.Created != 1 {
		t.Fatalf("import with exclusions: %+v", ar)
	}
}
