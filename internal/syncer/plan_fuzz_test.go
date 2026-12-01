package syncer

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// FuzzBuildPlan builds plans from random bank records and ledgers, and
// checks what keeps writes safe: each activity is written at most once per
// run, a date is never forced by the sync (only the user does that from
// Issues), no create targets an entry that has an activity, and every
// record is handled at most once.
func FuzzBuildPlan(f *testing.F) {
	f.Add([]byte{3, 1, 0, 2, 1, 1, 0, 1, 2, 0, 2, 3, 1, 0, 1, 2, 2, 1, 0, 0, 1, 3})
	f.Add([]byte{5, 4, 1, 1, 1, 2, 2, 0, 0, 3, 1, 1, 2, 0, 1, 4, 0, 2, 1, 1, 3, 0, 2, 2, 1})
	f.Fuzz(func(t *testing.T, b []byte) {
		i := 0
		next := func(n int) int {
			if i >= len(b) {
				return 0
			}
			i++
			return int(b[i-1]) % n
		}
		ids := []string{"r:E1:2026-11-10", "r:E2:2026-11-11", "r:E3:2026-11-12", "p:P1", "p:P2", "d:x1", "d:x2"}
		dates := []string{"2026-11-10", "2026-11-11", "2026-11-12", "2026-11-14", "2026-11-17"}
		amounts := []string{"10", "12", "5"}
		cps := []string{"Shop", "Cafe"}
		var recs []normalize.Record
		used := map[string]bool{}
		for range next(6) {
			id := ids[next(len(ids))]
			if used[id] {
				continue
			}
			used[id] = true
			status := "BOOK"
			if next(3) == 0 {
				status = "PDNG"
			}
			recs = append(recs, rec(id, status, dates[next(len(dates))], amounts[next(len(amounts))], cps[next(len(cps))]))
		}
		var entries []db.LedgerEntry
		states := []string{StateWritten, StateConfirmed, StateVoided, StateConflict, StateInvalid, StateWriteFailed, StateDeletedInWF}
		seen := map[string]bool{}
		for n := range next(6) {
			id := ids[next(len(ids))]
			if seen[id] {
				continue
			}
			seen[id] = true
			status := []string{wf.StatusPosted, wf.StatusPending, wf.StatusVoid}[next(3)]
			e := entry(int64(n+1), id, status, states[next(len(states))], dates[next(len(dates))], amounts[next(len(amounts))],
				cps[next(len(cps))], next(15), int64(next(3)))
			if e.State == StateInvalid || e.State == StateWriteFailed || (e.State == StateConflict && next(2) == 0) {
				e.WfActivityID = nil
			}
			js, _ := json.Marshal(rec(id, map[bool]string{true: "PDNG", false: "BOOK"}[status == wf.StatusPending], e.TxDate, e.Amount, deref(e.CounterpartyNorm)))
			e.RecordJson = string(js)
			entries = append(entries, e)
		}
		in := input(recs, entries)
		in.Complete = next(4) != 0
		p := BuildPlan(in)

		written := map[int64]ActionKind{}
		handled := map[string]bool{}
		for _, a := range p.Actions {
			if a.ForceDate {
				t.Fatalf("the sync forced a date: %+v", a)
			}
			if a.Rec != nil && a.Kind != ActConflict {
				if handled[a.Rec.ID] {
					t.Fatalf("record %s handled twice: %s", a.Rec.ID, describe(p))
				}
				handled[a.Rec.ID] = true
			}
			switch a.Kind {
			case ActPromote, ActUpdatePending, ActVoid, ActRedate:
				if a.Entry == nil || a.Entry.WfActivityID == nil {
					t.Fatalf("%v without an activity: %s", a.Kind, describe(p))
				}
				if k, dup := written[a.Entry.ID]; dup {
					t.Fatalf("entry %d written twice (%v, %v): %s", a.Entry.ID, k, a.Kind, describe(p))
				}
				written[a.Entry.ID] = a.Kind
			case ActCreate:
				if a.Entry != nil && a.Entry.WfActivityID != nil {
					t.Fatalf("create over entry %d that has an activity: %s", a.Entry.ID, describe(p))
				}
			}
		}
	})
}

func describe(p Plan) string {
	s := ""
	for _, a := range p.Actions {
		e := "-"
		if a.Entry != nil {
			e = fmt.Sprint(a.Entry.ID)
		}
		r := "-"
		if a.Rec != nil {
			r = a.Rec.ID
		}
		s += fmt.Sprintf("[%v %s→%s]", a.Kind, r, e)
	}
	return s
}
