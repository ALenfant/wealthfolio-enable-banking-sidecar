package syncer

import (
	"testing"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
)

func wfNoted(h *harness, id, date, typ, amount, note string) {
	wfActivity(h, id, date+"T00:00:00+00:00", typ, amount)
	h.wf.Modify(id, func(a *wffake.Activity) { a.Notes = &note })
}

func ticked(rows []PreviewRow) (n int, which []string) {
	for _, r := range rows {
		if r.Suggested {
			n++
			which = append(which, r.Record.Remittance[0])
		}
	}
	return n, which
}

func TestSuggestBreaksDateTiesByText(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	wfNoted(h, "m1", "2026-11-09", wf.TypeDeposit, "12.30", "Transfer from Insurer B - Ref 03/02")
	wfNoted(h, "m2", "2026-11-09", wf.TypeDeposit, "12.30", "Transfer from Insurer B - Ref 01/02")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "12.30", "CRDT", "INSURER B Ref 01/02"),
		btx("E2", "2026-11-10", "12.30", "CRDT", "INSURER B Ref 03/02")}}
	if n, which := ticked(previewRows(t, h)); n != 2 {
		t.Fatalf("ticked %d %v, want both", n, which)
	}
}

func TestSuggestLeavesEqualTextTiesUnticked(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	wfNoted(h, "m1", "2026-11-09", wf.TypeDeposit, "12.30", "Transfer from Insurer B - Refund")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "12.30", "CRDT", "INSURER B Ref 01/02"),
		btx("E2", "2026-11-10", "12.30", "CRDT", "INSURER B Ref 03/02")}}
	if n, which := ticked(previewRows(t, h)); n != 0 {
		t.Fatalf("ticked %v, want none", which)
	}
}

func TestSuggestTicksAsManyIdenticalRowsAsWealthfolioHas(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	wfNoted(h, "m1", "2026-11-09", wf.TypeDeposit, "5", "Fee refund")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "FEE REFUND"),
		btx("E2", "2026-11-10", "5", "CRDT", "FEE REFUND"), btx("E3", "2026-11-10", "5", "CRDT", "FEE REFUND")}}
	if n, _ := ticked(previewRows(t, h)); n != 1 {
		t.Fatalf("ticked %d, want 1", n)
	}
	wfNoted(h, "m2", "2026-11-09", wf.TypeDeposit, "5", "Fee refund")
	if n, _ := ticked(previewRows(t, h)); n != 2 {
		t.Fatalf("ticked %d, want 2", n)
	}
}

func TestSuggestIgnoresAccentsAndCase(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	wfNoted(h, "m1", "2026-11-09", wf.TypeWithdrawal, "3.10", "Café")
	wfNoted(h, "m2", "2026-11-09", wf.TypeWithdrawal, "3.10", "Thé")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "-3.10", "DBIT", "CAFE"),
		btx("E2", "2026-11-10", "-3.10", "DBIT", "THE")}}
	if n, which := ticked(previewRows(t, h)); n != 2 {
		t.Fatalf("ticked %d %v, want both", n, which)
	}
}

func TestSuggestGroupsEqualAmountsWrittenDifferently(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	wfNoted(h, "m1", "2026-11-09", wf.TypeDeposit, "5", "Fee refund")
	wfNoted(h, "m2", "2026-11-09", wf.TypeDeposit, "5.00", "Fee refund")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "FEE REFUND"),
		btx("E2", "2026-11-10", "5", "CRDT", "FEE REFUND")}}
	if n, _ := ticked(previewRows(t, h)); n != 2 {
		t.Fatalf("ticked %d, want 2", n)
	}
}
