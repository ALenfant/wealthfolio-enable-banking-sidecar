package syncer

import (
	"net/http/httptest"
	"testing"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
)

// wfServer is the Wealthfolio a test acts on as its user and inspects: the
// simulated one (wffake.Server) in every run, and a real one
// (wfreal.Real) in contract runs.
type wfServer interface {
	Get(id string) wf.ActivityDetails
	Raw(id string) map[string]any
	Has(id string) bool
	All() []wf.ActivityDetails
	UserEdit(id string, e wffake.Edit)
	UserAssign(id, taxonomy, category, source string)
	UserSplits(id string)
	UserEvent(id, event string)
	UserLink(outID, inID string)
	SetSpending(enabled bool, accounts ...string)
	Assignments(id string) []wffake.Assignment
	SplitCount(id string) int
	Event(id string) string
}

var _ wfServer = (*wffake.Server)(nil)

// wfBackend provides the Wealthfolio for one test.
type wfBackend struct {
	name string
	// real is true for a real Wealthfolio, where only what its API allows
	// can be done.
	real bool
	// open returns the server, the simulated one when it is (nil otherwise),
	// the sidecar's connection options, and two cash accounts to map.
	open func(t *testing.T) (srv wfServer, fake *wffake.Server, opts wf.Options, accounts [2]string)
}

// parallel marks t as parallel, except against a real Wealthfolio, whose
// Spending settings are global.
func (b wfBackend) parallel(t *testing.T) {
	if !b.real {
		t.Parallel()
	}
}

var simulated = wfBackend{name: "simulated", open: func(t *testing.T) (wfServer, *wffake.Server, wf.Options, [2]string) {
	f := wffake.New()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, f, wf.Options{BaseURL: srv.URL, Password: "pw"}, [2]string{"wf-cash", "wf-cash2"}
}}

// activities returns the Wealthfolio ids of a bank account's imported
// activities, in the order of its ledger (date, then import order).
func (h *harness) activities(t *testing.T, bankAccount int64) []string {
	t.Helper()
	es, err := h.e.Store.Q.ListLedgerEntries(h.ctx, bankAccount)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		if e.WfActivityID != nil {
			out = append(out, *e.WfActivityID)
		}
	}
	return out
}

// first returns the id of a bank account's first imported activity.
func (h *harness) first(t *testing.T, bankAccount int64) string {
	t.Helper()
	ids := h.activities(t, bankAccount)
	if len(ids) == 0 {
		t.Fatalf("bank account %d imported nothing", bankAccount)
	}
	return ids[0]
}

// writes counts the writes that reached Wealthfolio, from the journal
// (every write is journaled before it is sent).
func (h *harness) writes(t *testing.T) int {
	t.Helper()
	var n int
	if err := h.e.Store.DB.QueryRow(`SELECT COUNT(*) FROM wf_write_journal WHERE outcome IN ('ok', 'post_violation', 'in_flight')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// isTransfer reports whether an activity was converted to a transfer.
func isTransfer(a wf.ActivityDetails) bool {
	return a.ActivityType == wf.TypeTransferIn || a.ActivityType == wf.TypeTransferOut
}
