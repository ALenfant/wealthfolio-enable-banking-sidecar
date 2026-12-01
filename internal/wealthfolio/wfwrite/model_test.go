package wfwrite

import (
	"context"
	"flag"
	"fmt"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"pgregory.net/rapid"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
)

// mrow is the ground truth about one activity: what the user really did,
// which the writer can only infer.
type mrow struct {
	id, account, other string // other: the other side of a linked transfer
	inRow              bool   // the user changed the row (or its other side, which writes both)
	outOfRow           bool   // the user categorised, split or tagged the row
	lastOurs           string // the last status the writer wrote
	owned              bool   // the writer stored a content baseline
}

// snap is what the user could see of an activity.
type snap struct {
	raw    map[string]any
	splits int
	manual int // categories not set by a rule
	event  string
}

type model struct {
	r        *rig
	rows     []*mrow
	spending map[string]bool // accounts in Spending (with Spending on)
	fault    string          // armed for the next write
	extra    int
	// lost holds, for each row a write with a lost response reached, the
	// row as that write left it, until a later write reads the row again.
	lost map[string]map[string]any
}

func (m *model) row(id string) *mrow {
	for _, x := range m.rows {
		if x.id == id {
			return x
		}
	}
	return nil
}

func (m *model) snap() map[string]snap {
	out := map[string]snap{}
	for _, x := range m.rows {
		s := snap{raw: m.r.f.Raw(x.id), splits: m.r.f.SplitCount(x.id), event: m.r.f.Event(x.id)}
		for _, a := range m.r.f.Assignments(x.id) {
			if a.Source != wf.SourceRule {
				s.manual++
			}
		}
		out[x.id] = s
	}
	return out
}

// visible reports whether the writer can know the user touched the row.
func (m *model) visible(x *mrow) bool {
	if x == nil {
		return false
	}
	return x.inRow || (x.outOfRow && m.spending[x.account])
}

// changes lists what differs between two snapshots, as fields, or as the
// name of something no write may change.
func changes(a, b snap) (fs []Field, forbidden []string) {
	for _, k := range changedKeys(a.raw, b.raw) {
		switch k {
		case "comment":
			fs = append(fs, Notes)
		case "date":
			fs = append(fs, Date)
		case "amount":
			fs = append(fs, Amount)
		case "activityType", "subtype":
			fs = append(fs, Type)
		case "status":
			fs = append(fs, Status)
		case "needsReview":
			fs = append(fs, review)
		default:
			forbidden = append(forbidden, k)
		}
	}
	if b.splits < a.splits {
		fs = append(fs, Splits)
	}
	if b.manual < a.manual {
		forbidden = append(forbidden, "categories")
	}
	if b.event != a.event {
		forbidden = append(forbidden, "event")
	}
	return slices.Compact(fs), forbidden
}

// TestWriterModel runs random sequences of user edits, server changes,
// faults and writes, and checks after each write that the writer changed
// only what it may (I1, rule S, I8), never removed the user's data, and
// recorded what it saw (I2, I4, I7). WFEB_MODEL_CHECKS sets how many
// sequences run (default 200).
func TestWriterModel(t *testing.T) {
	n := os.Getenv("WFEB_MODEL_CHECKS")
	if f := flag.Lookup("rapid.checks"); n == "" && f != nil && f.Value.String() == f.DefValue {
		n = "200"
	}
	if n != "" {
		if err := flag.Set("rapid.checks", n); err != nil {
			t.Fatal(err)
		}
	}
	rapid.Check(t, func(rt *rapid.T) {
		r, done := openRig(rt)
		defer done()
		m := &model{r: r, spending: map[string]bool{}, lost: map[string]map[string]any{}}
		create := func(key, account, typ, status string) *mrow {
			notes := "bank " + key
			a, err := r.w.Create(context.Background(), CreateFromBank, wf.NewActivity{AccountID: account, ActivityType: typ,
				ActivityDate: "2026-11-10", Amount: "10", Currency: "EUR", Status: status, Notes: &notes, SourceSystem: "ENABLE_BANKING",
				SourceRecordID: key, IdempotencyKey: key, Metadata: `{"enableBanking":{"v":1}}`})
			if err != nil {
				rt.Fatal(err)
			}
			x := &mrow{id: a.ID, account: account, lastOurs: status, owned: true}
			m.rows = append(m.rows, x)
			return x
		}
		create("A", "wf-cash", wf.TypeWithdrawal, wf.StatusPending)
		create("B", "wf-cash2", wf.TypeDeposit, wf.StatusPosted)
		out := create("C", "wf-cash", wf.TypeWithdrawal, wf.StatusPosted)
		in := create("D", "wf-cash2", wf.TypeDeposit, wf.StatusPosted)
		if rapid.Bool().Draw(rt, "linked") {
			if res, err := r.w.ConvertTransfer(context.Background(), out.id, in.id, "wf-cash", "wf-cash2"); err != nil || res.Outcome != Written {
				rt.Fatalf("convert %+v %v", res, err)
			}
			out.other, in.other = in.id, out.id
		}
		pick := func(rt *rapid.T) *mrow { return rapid.SampledFrom(m.rows).Draw(rt, "row") }
		touch := func(x *mrow) {
			x.inRow = true
			if o := m.row(x.other); o != nil {
				o.inRow = true
			}
		}
		tax := func(x *mrow) string {
			if t := r.f.Get(x.id).ActivityType; t == wf.TypeDeposit || t == wf.TypeTransferIn {
				return "income_sources"
			}
			return "spending_categories"
		}

		rt.Repeat(map[string]func(*rapid.T){
			"": func(rt *rapid.T) {
				if n, j := len(r.f.Mutations()), len(r.journal(rt)); n > j {
					rt.Fatalf("%d writes sent, %d journaled", n, j)
				}
			},
			"user edits a field": func(rt *rapid.T) {
				x := pick(rt)
				e := wffake.Edit{}
				switch rapid.SampledFrom([]string{"notes", "date", "amount", "status", "review"}).Draw(rt, "field") {
				case "notes":
					e.Notes = wffake.S(rapid.SampledFrom([]string{"mine", "groceries", ""}).Draw(rt, "notes"))
				case "date":
					e.Date = wffake.S(rapid.SampledFrom([]string{"2026-11-09", "2026-11-11"}).Draw(rt, "date"))
				case "amount":
					e.Amount = wffake.S(rapid.SampledFrom([]string{"12", "10.5"}).Draw(rt, "amount"))
				case "status":
					e.Status = wffake.S(rapid.SampledFrom([]string{wf.StatusPending, wf.StatusPosted, wf.StatusVoid}).Draw(rt, "status"))
				case "review":
					b := true
					e.NeedsReview = &b
				}
				before := r.f.Raw(x.id)
				r.f.UserEdit(x.id, e)
				if len(changedKeys(before, r.f.Raw(x.id))) == 0 {
					// The same value saved again leaves nothing to protect,
					// and after a lost response nothing to see either.
					return
				}
				touch(x)
			},
			"user edits at the instant of our write": func(rt *rapid.T) {
				x := pick(rt)
				if !x.owned {
					rt.Skip("no content baseline yet")
				}
				r.f.CollideNext()
				r.f.UserEdit(x.id, wffake.Edit{Notes: wffake.S("same instant")})
				// The other side of a pair keeps its timestamp and notes: only
				// this row shows the edit, and the pair is protected through it.
				x.inRow = true
			},
			"user categorises": func(rt *rapid.T) {
				x := pick(rt)
				src := rapid.SampledFrom([]string{wf.SourceManual, wf.SourceImport, wf.SourceRule}).Draw(rt, "source")
				if src == wf.SourceRule && len(r.f.Assignments(x.id)) > 0 {
					rt.Skip("rules only categorise uncategorised activities")
				}
				r.f.UserAssign(x.id, tax(x), "cat_x", src)
				if src != wf.SourceRule {
					x.outOfRow = true
				}
			},
			"user splits": func(rt *rapid.T) {
				x := pick(rt)
				r.f.UserSplits(x.id)
				x.outOfRow = true
			},
			"user tags an event": func(rt *rapid.T) {
				x := pick(rt)
				r.f.UserEvent(x.id, "ev1")
				x.outOfRow = true
			},
			"Spending changes": func(rt *rapid.T) {
				var accts []string
				m.spending = map[string]bool{}
				for _, a := range []string{"wf-cash", "wf-cash2"} {
					if rapid.Bool().Draw(rt, "in spending "+a) {
						accts = append(accts, a)
						m.spending[a] = true
					}
				}
				r.f.SetSpending(len(accts) > 0, accts...)
				if len(accts) == 0 {
					m.spending = map[string]bool{}
				}
			},
			"Wealthfolio adds a field": func(rt *rapid.T) {
				m.extra++
				r.f.ExtraField(pick(rt).id, fmt.Sprintf("newField%d", m.extra), "v")
			},
			"a fault is armed": func(rt *rapid.T) {
				m.fault = rapid.SampledFrom([]string{"drop response", "drop request", "edit during write", "server error"}).Draw(rt, "fault")
			},
			"the writer writes": func(rt *rapid.T) { m.write(rt, pick(rt), touch) },
		})
	})
}

var modelIntents = []Intent{BookPending, UpdatePending, MoveDate, VoidFromBank, UserBankFigures, UserMoveDate, UserVoid}

// allowed is the model's own copy of the ownership table, kept apart from
// permitted so that a change to one is caught by the other.
func allowed(in Intent, touched, linked, removeSplits bool) fields {
	bank := newFields(Notes, Date, Amount, Type, Status)
	var f fields
	switch in {
	case BookPending, UpdatePending:
		f = bank
		if touched {
			f = newFields(Status)
		}
	case MoveDate, VoidFromBank:
		f = bank
		if touched {
			f = newFields()
		}
	case UserBankFigures:
		f = bank
		if touched {
			f = newFields(Date, Amount, Status)
		}
	case UserMoveDate:
		f = newFields(Date, Notes)
		if touched {
			f = newFields(Date)
		}
	case UserVoid:
		f = newFields(Status)
	}
	if linked {
		delete(f, Type)
	}
	if removeSplits {
		f[Splits] = true
	}
	return f
}

func (m *model) write(rt *rapid.T, x *mrow, touch func(*mrow)) {
	r := m.r
	in := rapid.SampledFrom(modelIntents).Draw(rt, "intent")
	tg := Target{}
	if rapid.Bool().Draw(rt, "set notes") {
		tg.Notes = str(rapid.SampledFrom([]string{"bank A", "bank B 2"}).Draw(rt, "notes"))
	}
	if rapid.Bool().Draw(rt, "set day") {
		tg.Day = rapid.SampledFrom([]string{"2026-11-10", "2026-11-12"}).Draw(rt, "day")
	}
	if rapid.Bool().Draw(rt, "set amount") {
		d := decimal.RequireFromString(rapid.SampledFrom([]string{"10", "10.00", "11"}).Draw(rt, "amount"))
		tg.Amount = &d
	}
	if rapid.Bool().Draw(rt, "set type") {
		tg.Type = rapid.SampledFrom([]string{wf.TypeWithdrawal, wf.TypeDeposit}).Draw(rt, "type")
	}
	if rapid.Bool().Draw(rt, "set status") {
		tg.Status = rapid.SampledFrom([]string{wf.StatusPending, wf.StatusPosted, wf.StatusVoid}).Draw(rt, "status")
	}
	opt := Options{}
	if !in.fromBank() {
		opt.RemoveSplits = rapid.Bool().Draw(rt, "remove splits")
	}
	other := m.row(x.other)
	affected := []*mrow{x}
	if other != nil {
		affected = append(affected, other)
	}
	visible := m.visible(x) || m.visible(other)
	inRowBefore := map[string]bool{}
	for _, a := range affected {
		inRowBefore[a.id] = a.inRow
	}

	before := m.snap()
	fault := m.fault
	m.fault = ""
	f := r.f
	switch fault {
	case "drop response":
		f.Mu.Lock()
		f.DropNextResponse = true
		f.Mu.Unlock()
	case "drop request":
		f.Mu.Lock()
		f.DropNextRequest = true
		f.Mu.Unlock()
	case "server error":
		f.Mu.Lock()
		f.FailPut = true
		f.Mu.Unlock()
	case "edit during write":
		f.Mu.Lock()
		f.BeforeApply = func(op string, ids []string) {
			f.BeforeApply = nil
			f.UserEdit(x.id, wffake.Edit{Notes: wffake.S("edited meanwhile")})
			touch(x)
			before = m.snap() // the user's edit is not the writer's
			visible = true    // and the writer must not undo it
		}
		f.Mu.Unlock()
	}
	res, err := r.w.Update(context.Background(), in, x.id, tg, opt)
	f.Mu.Lock()
	f.DropNextResponse, f.DropNextRequest, f.FailPut, f.BeforeApply = false, false, false, nil
	f.Mu.Unlock()
	if err != nil {
		rt.Fatalf("update: %v", err)
	}
	rt.Logf("WRITE %s %s %s fault=%q → %s touched=%v %v dropped=%v", in, x.id, tg.describe(), fault, res.Outcome, res.Touched, res.Reasons, res.Dropped)
	after := m.snap()

	applied := res.Outcome == Written || (fault == "drop response" && res.Outcome == Failed)
	for _, a := range affected {
		fs, forbidden := changes(before[a.id], after[a.id])
		if len(forbidden) > 0 {
			rt.Fatalf("%s %s on %s changed %v (result %+v)", in, tg.describe(), a.id, forbidden, res)
		}
		if !applied && len(fs) > 0 {
			rt.Fatalf("%s with outcome %s changed %v on %s", in, res.Outcome, fs, a.id)
		}
		perm := allowed(in, visible, a.other != "", opt.RemoveSplits)
		if a != x && before[a.id].raw["status"] != after[a.id].raw["status"] {
			perm[review] = true
		}
		for _, fl := range fs {
			if !perm[fl] {
				rt.Fatalf("%s %s on %s (visible touch %v) changed %s: %v → %v (result %+v)", in, tg.describe(), a.id, visible, fl,
					before[a.id].raw, after[a.id].raw, res)
			}
		}
		from, to := before[a.id].raw["status"], after[a.id].raw["status"]
		if visible && in.fromBank() && from != to {
			ok := from == a.lastOurs && ((from == wf.StatusPending && to == wf.StatusPosted) ||
				(from == wf.StatusVoid && (to == wf.StatusPosted || to == wf.StatusPending)))
			if !ok {
				rt.Fatalf("rule S: %s moved %s from %v to %v (last ours %s)", in, a.id, from, to, a.lastOurs)
			}
		}
		// An edit made in the row before the write is recorded for good once
		// the writer read the row: the row itself always, the other side of
		// a pair once the writer reviewed a write. After a write whose
		// response was lost, edits that end where that write left the row
		// cannot be told from it, and leave nothing to protect.
		judged := res.Outcome == Written || res.Outcome == Refused || res.Outcome == Conflict
		if a == x {
			judged = judged || res.Outcome == Unchanged
		}
		if left, ok := m.lost[a.id]; ok && judged {
			delete(m.lost, a.id)
			if len(changedKeys(left, before[a.id].raw)) == 0 {
				judged = false
			}
		}
		if inRowBefore[a.id] && judged {
			st, err := r.st.Q.GetActivityState(context.Background(), a.id)
			if err != nil || st.TouchedAt == nil {
				rt.Fatalf("%s edited by the user but not marked touched (%+v, %v)", a.id, st, err)
			}
		}
	}
	if applied {
		for _, a := range affected {
			s, _ := after[a.id].raw["status"].(string)
			a.lastOurs = s
			a.owned = res.Outcome == Written
			if res.Outcome != Written {
				m.lost[a.id] = after[a.id].raw
			}
		}
	}
}

func (t Target) describe() string {
	var parts []string
	if t.Notes != nil {
		parts = append(parts, "notes="+*t.Notes)
	}
	if t.Day != "" {
		parts = append(parts, "day="+t.Day)
	}
	if t.Amount != nil {
		parts = append(parts, "amount="+t.Amount.String())
	}
	if t.Type != "" {
		parts = append(parts, "type="+t.Type)
	}
	if t.Status != "" {
		parts = append(parts, "status="+t.Status)
	}
	return "{" + strings.Join(parts, " ") + "}"
}

type tb interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

// openRig is newRig for tests without Cleanup; done releases it.
func openRig(t tb) (*rig, func()) {
	t.Helper()
	st, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	f := wffake.New()
	srv := httptest.NewServer(f)
	c, w, err := Open(wf.Options{BaseURL: srv.URL, Password: "pw"}, st)
	if err != nil {
		t.Fatal(err)
	}
	w.Now = func() time.Time { return time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC) }
	return &rig{f: f, c: c, w: w, st: st}, func() { srv.Close(); st.Close() }
}
