package wfwrite

import (
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
)

type rig struct {
	f  *wffake.Server
	c  *wf.Client
	w  *Writer
	st *store.Store
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r, done := openRig(t)
	t.Cleanup(done)
	return r
}

// journal returns the outcomes of the journal entries, oldest first.
func (r *rig) journal(t tb) []string {
	t.Helper()
	rows, err := r.st.DB.Query(`SELECT intent || ':' || outcome FROM wf_write_journal ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		out = append(out, s)
	}
	return out
}
