package syncer

import (
	"testing"
	"time"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
)

func TestPausedAccountMakesRunPartial(t *testing.T) {
	t.Parallel()
	h := breakerSetup(t)
	rep, err := h.e.Run(h.ctx, scheduled)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Accounts[0].Reason != "breaker" || rep.Status != StatusPartial {
		t.Fatalf("paused account, run status %q (%+v)", rep.Status, rep.Accounts[0])
	}
}

func TestBackoffSkipKeepsRunOK(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.bank.pages = [][]eb.Transaction{{btx("E1", "2026-11-10", "5", "CRDT", "x")}}
	h.run(t, attended)
	h.e.setBackoff(h.ctx, 1, h.now.Add(6*time.Hour), "rate_limited")
	*h.now = h.now.Add(time.Hour)
	rep, _ := h.e.Run(h.ctx, scheduled)
	if rep.Accounts[0].Reason != "backoff" || rep.Status != StatusOK {
		t.Fatalf("back-off skip: run %q (%+v)", rep.Status, rep.Accounts[0])
	}
}

func TestLastSuccessRecorded(t *testing.T) {
	t.Parallel()
	h := breakerSetup(t)
	m, _ := h.e.Store.Q.GetMapping(h.ctx, 1)
	if m.LastSuccessAt == nil || *m.LastSuccessAt != "2026-11-17T12:00:00Z" {
		t.Fatalf("last success after the first import = %v", m.LastSuccessAt)
	}
	h.run(t, scheduled) // paused by the breaker: not a success
	if m, _ := h.e.Store.Q.GetMapping(h.ctx, 1); *m.LastSuccessAt != "2026-11-17T12:00:00Z" {
		t.Fatalf("a paused run counted as a success: %v", *m.LastSuccessAt)
	}
}
