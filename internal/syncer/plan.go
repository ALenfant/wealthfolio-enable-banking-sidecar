package syncer

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// The planner turns one complete bank response plus the ledger into actions
// (DESIGN.md §9, §15). It is pure: no I/O, fully deterministic.

// ActionKind enumerates planner decisions.
type ActionKind int

const (
	ActCreate        ActionKind = iota // new activity (or retry of an unresolved entry)
	ActPromote                         // PENDING or VOID entry → POSTED with the booked record
	ActUpdatePending                   // open PENDING entry: new amount/date, or VOID → PENDING
	ActVoid                            // vanished pending entry → VOID
	ActConflict                        // record held for the user (ambiguous or changed economics)
	ActMiss                            // pending entry absent from a covering complete fetch
	ActAlias                           // known entry listed under another id: record the id, write nothing
	ActRedate                          // posted entry the bank moved to another day: move its activity
)

// Action is one planned change. Entry is nil for new records.
type Action struct {
	Kind   ActionKind
	Rec    *normalize.Record
	Entry  *db.LedgerEntry
	Alias  string          // record ID to record as an alias of Entry
	Reason string          // conflicts
	Target *db.LedgerEntry // lookalike conflicts: the imported entry the record resembles
	// Targets are, for a held record, the imported entries it may be after
	// the bank moved it to another day.
	Targets []*db.LedgerEntry
	Missed  int64 // ActMiss / ActVoid: new missed-fetch count
	// ForceDate moves the activity to the record's date even if the user
	// edited it (the user asked for it); its other fields stay theirs.
	ForceDate bool
}

// PlanInput is everything the planner looks at.
type PlanInput struct {
	Records         []normalize.Record // in window, unique IDs
	Entries         []db.LedgerEntry   // all ledger entries of the account
	Aliases         map[string]int64   // alias record ID → entry ID
	Complete        bool               // the fetch read every page
	CoverFrom       string             // fetch window (YYYY-MM-DD)
	CoverTo         string
	ImportPending   bool
	MatchWindowDays int
	VanishAfterDays int
	Now             time.Time
}

// Plan is the planner's output.
type Plan struct {
	Actions    []Action
	Seen       []int64 // entries whose record was returned (touch: last seen, misses reset)
	Revived    []int64 // kept entries whose record the bank lists again (their issues are closed)
	Unchanged  int
	Superseded int // stale pending copies ignored because the booked version won
}

func open(e *db.LedgerEntry) bool {
	return e.Status == wf.StatusPending && (e.State == StateWritten || e.State == StateConfirmed)
}

func absDays(a, b string) int {
	ta, err1 := time.Parse(time.DateOnly, a)
	tb, err2 := time.Parse(time.DateOnly, b)
	if err1 != nil || err2 != nil {
		return 1 << 30
	}
	d := int(ta.Sub(tb).Hours() / 24)
	if d < 0 {
		d = -d
	}
	return d
}

// BuildPlan runs the phases P0–P6.
func BuildPlan(in PlanInput) Plan {
	var p Plan
	byID := map[int64]*db.LedgerEntry{}
	byRecord := map[string]*db.LedgerEntry{}
	for i := range in.Entries {
		e := &in.Entries[i]
		byID[e.ID] = e
		byRecord[e.RecordID] = e
	}
	lookup := func(recordID string) *db.LedgerEntry {
		if e := byRecord[recordID]; e != nil {
			return e
		}
		if id, ok := in.Aliases[recordID]; ok {
			return byID[id]
		}
		return nil
	}

	recs := make([]*normalize.Record, len(in.Records))
	for i := range in.Records {
		recs[i] = &in.Records[i]
	}
	sort.SliceStable(recs, func(i, j int) bool {
		a, b := recs[i], recs[j]
		if a.Booked() != b.Booked() {
			return a.Booked()
		}
		if a.Date != b.Date {
			return a.Date < b.Date
		}
		if c := a.Amount.Cmp(b.Amount); c != 0 {
			return c < 0
		}
		return a.ID < b.ID
	})

	// Entries whose pending record is still in this response.
	present := map[int64]bool{}
	for _, r := range recs {
		if e := lookup(r.ID); e != nil && !r.Booked() {
			present[e.ID] = true
		}
	}

	usedEntry := map[int64]bool{}
	usedRec := map[*normalize.Record]bool{}
	held := map[int64]bool{} // entries held by ambiguous pairings: never voided this run
	seen := func(e *db.LedgerEntry) {
		p.Seen = append(p.Seen, e.ID)
		if e.KeptAt != nil {
			p.Revived = append(p.Revived, e.ID)
		}
	}

	// handleKnown applies the ID-match rules to a record whose entry is known.
	handleKnown := func(r *normalize.Record, e *db.LedgerEntry) {
		usedEntry[e.ID], usedRec[r] = true, true
		seen(e)
		switch {
		case e.State == StateDeletedInWF || e.State == StateSkippedByUser:
			p.Unchanged++
		case e.State == StateConflict:
			p.Unchanged++ // held for the user
		case e.State == StateInvalid || e.State == StateWriteFailed:
			p.Actions = append(p.Actions, Action{Kind: ActCreate, Rec: r, Entry: e})
		case r.Booked() && (e.Status == wf.StatusPending || e.Status == wf.StatusVoid):
			p.Actions = append(p.Actions, Action{Kind: ActPromote, Rec: r, Entry: e})
		case r.Booked(): // POSTED
			if e.Fingerprint != r.Fingerprint {
				p.Actions = append(p.Actions, Action{Kind: ActConflict, Rec: r, Entry: e,
					Reason: "the bank changed the date, amount or direction of a transaction already imported"})
			} else {
				p.Unchanged++
			}
		case e.Status == wf.StatusPending: // pending record, open pending entry
			if e.Fingerprint != r.Fingerprint {
				p.Actions = append(p.Actions, Action{Kind: ActUpdatePending, Rec: r, Entry: e})
			} else {
				p.Unchanged++
			}
		case e.Status == wf.StatusVoid: // pending again after being voided
			p.Actions = append(p.Actions, Action{Kind: ActUpdatePending, Rec: r, Entry: e})
		default: // pending record whose entry is already POSTED: booked wins
			p.Superseded++
		}
	}

	// Same-day occurrences share a base ID and are numbered -2, -3, … in bank
	// order, so the numbers can swap (the bank reorders them) or shift (the
	// window no longer includes an earlier one). A booked record whose ID
	// points at a different transaction is matched to the sibling with the
	// same base and the same economics instead (DESIGN.md §7.1, §20).
	byBase := map[string][]*db.LedgerEntry{}
	for i := range in.Entries {
		e := &in.Entries[i]
		byBase[baseID(e.RecordID)] = append(byBase[baseID(e.RecordID)], e)
	}
	sibling := func(r *normalize.Record) *db.LedgerEntry {
		for _, e := range byBase[baseID(r.ID)] {
			if !usedEntry[e.ID] && e.RecordID != r.ID && e.Status == wf.StatusPosted &&
				(e.State == StateWritten || e.State == StateConfirmed) && e.Fingerprint == r.Fingerprint {
				return e
			}
		}
		return nil
	}

	// P1: booked records by ID or alias, in three passes so the outcome does
	// not depend on record order: (a) IDs pointing at the same transaction,
	// (b) records matching a sibling of their base ID, (c) the rest. In (c), a
	// record whose ID entry a sibling match already claimed is a different,
	// new transaction that took a shifted ID: it gets a fresh, unused
	// occurrence ID (its own one would collide with the other activity's
	// idempotency key) and continues as new.
	var mismatched []*normalize.Record
	for _, r := range recs {
		if !r.Booked() {
			continue
		}
		e := lookup(r.ID)
		if e == nil {
			continue
		}
		if !usedEntry[e.ID] && (e.Status != wf.StatusPosted || e.Fingerprint == r.Fingerprint) {
			handleKnown(r, e)
			continue
		}
		mismatched = append(mismatched, r)
	}
	// R1: booked records the ledger does not know under their id, or whose id
	// now points at another transaction, are paired with the posted entry
	// they describe: same date, amount, currency, direction and description.
	// Identical rows are paired by count. A bank that renumbers or renames its
	// references so neither creates duplicates nor reports false changes
	// (DESIGN.md §7.1, §15).
	contentKey := func(fp string, r normalize.Record) string { return fp + "\x1e" + normalize.TextKey(r) }
	// An entry whose own id came back (with other economics) belongs to that
	// record: it is a change to report, never a row for another record to take.
	reserved := map[int64]bool{}
	for _, r := range recs {
		if e := lookup(r.ID); e != nil && !usedEntry[e.ID] {
			reserved[e.ID] = true
		}
	}
	stateRank := map[string]int{StateWritten: 0, StateConfirmed: 0, StateConflict: 1, StateInvalid: 2, StateWriteFailed: 2,
		StateDeletedInWF: 3, StateSkippedByUser: 3}
	byContent := map[string][]*db.LedgerEntry{}
	for i := range in.Entries {
		e := &in.Entries[i]
		if _, ok := stateRank[e.State]; !ok || usedEntry[e.ID] || reserved[e.ID] || e.Status != wf.StatusPosted {
			continue
		}
		if t, ok := textOf(e); ok {
			k := contentKey(e.Fingerprint, t)
			byContent[k] = append(byContent[k], e)
		}
	}
	for _, es := range byContent {
		sort.SliceStable(es, func(i, j int) bool {
			if a, b := stateRank[es[i].State], stateRank[es[j].State]; a != b {
				return a < b
			}
			return es[i].ID < es[j].ID
		})
	}
	for _, r := range recs {
		// A row without description gives no evidence beyond its economics.
		if !r.Booked() || usedRec[r] || !normalize.HasText(*r) {
			continue
		}
		k := contentKey(r.Fingerprint, *r)
		es := byContent[k]
		if len(es) == 0 {
			continue
		}
		e := es[0]
		byContent[k] = es[1:]
		alias := ""
		if lookup(r.ID) == nil {
			alias = r.ID
		}
		if e.State == StateInvalid || e.State == StateWriteFailed {
			// Retried under the entry's own id: an earlier attempt may have
			// reached Wealthfolio under its idempotency key.
			usedEntry[e.ID], usedRec[r] = true, true
			seen(e)
			rr := *r
			rr.ID = e.RecordID
			p.Actions = append(p.Actions, Action{Kind: ActCreate, Rec: &rr, Entry: e, Alias: alias})
			continue
		}
		handleKnown(r, e)
		if alias != "" {
			p.Actions = append(p.Actions, Action{Kind: ActAlias, Rec: r, Entry: e, Alias: alias})
		}
	}

	// R1, entries rebuilt from Wealthfolio: no description to compare, so a
	// record pairs with one by economics only when every unmatched record of
	// those economics reads the same, and the counterparties do not differ.
	rebuiltBy := map[string][]*db.LedgerEntry{}
	for i := range in.Entries {
		e := &in.Entries[i]
		if rank, ok := stateRank[e.State]; ok && rank != 1 && rank != 2 && !usedEntry[e.ID] && !reserved[e.ID] && e.Status == wf.StatusPosted && isRebuilt(e) {
			rebuiltBy[e.Fingerprint] = append(rebuiltBy[e.Fingerprint], e)
		}
	}
	oneText := map[string]bool{}
	firstText := map[string]string{}
	for _, r := range recs {
		if !r.Booked() || usedRec[r] || !normalize.HasText(*r) || len(rebuiltBy[r.Fingerprint]) == 0 {
			continue
		}
		t := normalize.TextKey(*r)
		if first, seen := firstText[r.Fingerprint]; !seen {
			firstText[r.Fingerprint], oneText[r.Fingerprint] = t, true
		} else if first != t {
			oneText[r.Fingerprint] = false
		}
	}
	for _, r := range recs {
		if !r.Booked() || usedRec[r] || !normalize.HasText(*r) || !oneText[r.Fingerprint] {
			continue
		}
		es := rebuiltBy[r.Fingerprint]
		for i, e := range es {
			if e.CounterpartyNorm != nil && *e.CounterpartyNorm != "" && r.CounterpartyNorm != "" && *e.CounterpartyNorm != r.CounterpartyNorm {
				continue
			}
			rebuiltBy[r.Fingerprint] = append(es[:i:i], es[i+1:]...)
			alias := ""
			if lookup(r.ID) == nil {
				alias = r.ID
			}
			handleKnown(r, e)
			if alias != "" {
				p.Actions = append(p.Actions, Action{Kind: ActAlias, Rec: r, Entry: e, Alias: alias})
			}
			break
		}
	}

	var rest []*normalize.Record
	for _, r := range mismatched {
		if usedRec[r] {
			continue
		}
		if sib := sibling(r); sib != nil {
			handleKnown(r, sib)
			continue
		}
		rest = append(rest, r)
	}
	taken := map[string]bool{}
	for _, r := range recs {
		taken[r.ID] = true
	}
	own := map[*normalize.Record]*db.LedgerEntry{} // records whose own entry may have moved: decided in R2
	for _, r := range rest {
		if e := lookup(r.ID); !usedEntry[e.ID] {
			if in.Complete && movedOnly(r, e) {
				own[r] = e
				continue
			}
			handleKnown(r, e) // the bank changed this transaction: conflict
			continue
		}
		base := baseID(r.ID)
		for n := 2; ; n++ {
			id := fmt.Sprintf("%s-%d", base, n)
			if !taken[id] && lookup(id) == nil {
				taken[id] = true
				r.ID = id
				break
			}
		}
	}

	if in.Complete {
		redate(&p, in, recs, own, lookup, usedEntry, usedRec, held, handleKnown, seen)
	}

	// P2: booked ↔ open pending pairing (same direction and amount, ±window).
	for _, r := range recs {
		if !r.Booked() || usedRec[r] {
			continue
		}
		var cands []*db.LedgerEntry
		for i := range in.Entries {
			e := &in.Entries[i]
			// A kept row (dropped by the bank, edited by the user) is only
			// matched again by its own id: pairing could absorb another payment.
			if usedEntry[e.ID] || !open(e) || e.KeptAt != nil || e.Direction != r.Direction || e.Amount != r.Amount.String() {
				continue
			}
			if absDays(e.TxDate, r.Date) <= in.MatchWindowDays {
				cands = append(cands, e)
			}
		}
		// A pending row that vanished from the response is the one that was
		// just booked. A pending row the bank still lists is only accepted when
		// the counterparty matches (a stale pending copy next to its booked
		// version); otherwise it is a different, still pending transaction of
		// the same amount and must not be consumed.
		var gone, stale []*db.LedgerEntry
		for _, e := range cands {
			switch {
			case !present[e.ID]:
				gone = append(gone, e)
			case r.CounterpartyNorm != "" && e.CounterpartyNorm != nil && *e.CounterpartyNorm == r.CounterpartyNorm:
				stale = append(stale, e)
			}
		}
		cands = gone
		if len(cands) == 0 {
			cands = stale
		}
		cands = narrow(cands, r)
		switch len(cands) {
		case 0:
		case 1:
			e := cands[0]
			usedEntry[e.ID], usedRec[r] = true, true
			seen(e)
			p.Actions = append(p.Actions, Action{Kind: ActPromote, Rec: r, Entry: e, Alias: r.ID})
		default:
			usedRec[r] = true
			for _, e := range cands {
				held[e.ID] = true
			}
			p.Actions = append(p.Actions, Action{Kind: ActConflict, Rec: r,
				Reason: "several pending transactions could be this booked one; pick the match or create it as new"})
		}
	}

	// P3: pending records by ID or alias (booked wins over stale copies).
	for _, r := range recs {
		if r.Booked() || usedRec[r] || !in.ImportPending {
			continue
		}
		if e := lookup(r.ID); e != nil {
			if usedEntry[e.ID] {
				usedRec[r] = true
				p.Superseded++
				continue
			}
			handleKnown(r, e)
		}
	}

	// P4: pending amount-change pairing (complete fetch only). Candidates are
	// computed for all new pending records at once; a pair is accepted only
	// when it is unique in both directions, otherwise every record involved is
	// held as a conflict and its candidate entries are not voided.
	if in.Complete && in.ImportPending {
		matches := map[*normalize.Record][]*db.LedgerEntry{}
		byEntry := map[int64][]*normalize.Record{}
		var order []*normalize.Record
		for _, r := range recs {
			if r.Booked() || usedRec[r] || r.CounterpartyNorm == "" || lookup(r.ID) != nil {
				continue
			}
			for i := range in.Entries {
				e := &in.Entries[i]
				if usedEntry[e.ID] || !open(e) || e.KeptAt != nil || present[e.ID] || e.Direction != r.Direction ||
					e.CounterpartyNorm == nil || *e.CounterpartyNorm != r.CounterpartyNorm || absDays(e.TxDate, r.Date) > 2 {
					continue
				}
				matches[r] = append(matches[r], e)
				byEntry[e.ID] = append(byEntry[e.ID], r)
			}
			if len(matches[r]) > 0 {
				order = append(order, r)
			}
		}
		for _, r := range order {
			cands := matches[r]
			if len(cands) == 1 && len(byEntry[cands[0].ID]) == 1 {
				e := cands[0]
				usedEntry[e.ID], usedRec[r] = true, true
				seen(e)
				p.Actions = append(p.Actions, Action{Kind: ActUpdatePending, Rec: r, Entry: e, Alias: r.ID})
				continue
			}
			usedRec[r] = true
			for _, e := range cands {
				held[e.ID] = true
			}
			p.Actions = append(p.Actions, Action{Kind: ActConflict, Rec: r,
				Reason: "a pending transaction changed and cannot be matched unambiguously; pick the match or create it as new"})
		}
	}

	// P5: everything left is new, unless a booked record has the economics
	// (date, amount, currency, direction) of an imported transaction whose own
	// record this complete fetch no longer returned: the bank changed its id
	// (or, without a reference, the text the derived id is built from), and
	// creating it would duplicate the activity (DESIGN.md §15, §20). The
	// counterparty is deliberately ignored: banks rewrite it. Held for the user.
	lookalike := func(r *normalize.Record) *db.LedgerEntry {
		if !in.Complete || !r.Booked() {
			return nil
		}
		for i := range in.Entries {
			e := &in.Entries[i]
			if usedEntry[e.ID] || e.Status != wf.StatusPosted || (e.State != StateWritten && e.State != StateConfirmed) ||
				e.Fingerprint != r.Fingerprint || e.TxDate < in.CoverFrom || e.TxDate > in.CoverTo {
				continue
			}
			return e
		}
		return nil
	}
	for _, r := range recs {
		if usedRec[r] {
			continue
		}
		if !r.Booked() && !in.ImportPending {
			continue
		}
		if e := lookup(r.ID); e != nil { // known but already used (e.g. alias of a promoted entry)
			p.Superseded++
			continue
		}
		if t := lookalike(r); t != nil {
			usedRec[r] = true
			p.Actions = append(p.Actions, Action{Kind: ActConflict, Rec: r, Target: t,
				Reason: "this transaction is identical to one already imported whose bank id disappeared; the bank probably changed its ids"})
			continue
		}
		p.Actions = append(p.Actions, Action{Kind: ActCreate, Rec: r})
	}

	// P0: retry unresolved entries the bank no longer returned.
	for i := range in.Entries {
		e := &in.Entries[i]
		if !usedEntry[e.ID] && (e.State == StateInvalid || e.State == StateWriteFailed) {
			p.Actions = append(p.Actions, Action{Kind: ActCreate, Entry: e})
		}
	}

	// P6: open pending entries not seen in a covering complete fetch.
	if in.Complete {
		for i := range in.Entries {
			e := &in.Entries[i]
			if usedEntry[e.ID] || held[e.ID] || !open(e) || e.KeptAt != nil || e.TxDate < in.CoverFrom || e.TxDate > in.CoverTo {
				continue
			}
			missed := e.MissedCompleteFetches + 1
			lastSeen, _ := time.Parse(time.RFC3339, e.LastSeenAt)
			if missed >= 2 && in.Now.Sub(lastSeen) >= time.Duration(in.VanishAfterDays)*24*time.Hour {
				p.Actions = append(p.Actions, Action{Kind: ActVoid, Entry: e, Missed: missed})
			} else {
				p.Actions = append(p.Actions, Action{Kind: ActMiss, Entry: e, Missed: missed})
			}
		}
	}
	return p
}

// RedateWindowDays is how far the bank may move a booked row to another day
// for it to still be matched to the row already imported (DESIGN.md §15).
const RedateWindowDays = 3

// redatable reports whether a posted entry may be record r moved by the bank
// to another day: same direction and amount, a few days apart.
func redatable(r *normalize.Record, e *db.LedgerEntry) bool {
	d := absDays(e.TxDate, r.Date)
	return e.Status == wf.StatusPosted && e.Direction == r.Direction && e.Amount == r.Amount.String() && d >= 1 && d <= RedateWindowDays
}

// movedOnly reports whether a record's own entry differs from it only by
// its date, within the window: the bank moved it.
func movedOnly(r *normalize.Record, e *db.LedgerEntry) bool {
	return (e.State == StateWritten || e.State == StateConfirmed) && redatable(r, e)
}

// redate is phase R2: booked records not matched yet are paired with an
// imported row the bank moved to their day. Records and candidate entries
// are grouped (any candidate link joins them); a group is applied only if it
// is certain: every link strong (the record's own entry, or the same non-empty
// description with the entry inside this read), no open pending row that
// could be the record instead, and either one record for one entry or rows
// all identical (paired by count). Other groups are held for the user;
// records left unpaired go on to the next phases.
func redate(p *Plan, in PlanInput, recs []*normalize.Record, own map[*normalize.Record]*db.LedgerEntry,
	lookup func(string) *db.LedgerEntry, usedEntry map[int64]bool, usedRec map[*normalize.Record]bool,
	held map[int64]bool, handleKnown func(*normalize.Record, *db.LedgerEntry), seen func(*db.LedgerEntry)) {
	type edge struct {
		e      *db.LedgerEntry
		strong bool
	}
	edges := map[*normalize.Record][]edge{}
	var order []*normalize.Record
	for _, r := range recs {
		if !r.Booked() || usedRec[r] || (own[r] == nil && lookup(r.ID) != nil) {
			continue
		}
		for i := range in.Entries {
			e := &in.Entries[i]
			if usedEntry[e.ID] || !redatable(r, e) {
				continue
			}
			switch e.State {
			case StateWritten, StateConfirmed, StateDeletedInWF, StateSkippedByUser:
			default:
				continue
			}
			strong := e == own[r]
			if !strong {
				t, ok := textOf(e)
				switch {
				case !ok && (e.State == StateWritten || e.State == StateConfirmed):
				case !ok || normalize.TextKey(t) != normalize.TextKey(*r):
					continue
				default:
					strong = normalize.HasText(*r) && e.TxDate >= in.CoverFrom && e.TxDate <= in.CoverTo
				}
			}
			edges[r] = append(edges[r], edge{e, strong})
		}
		if len(edges[r]) > 0 {
			order = append(order, r)
		}
	}

	// Groups: records joined through shared candidate entries.
	parent := map[*normalize.Record]*normalize.Record{}
	var find func(r *normalize.Record) *normalize.Record
	find = func(r *normalize.Record) *normalize.Record {
		if parent[r] == nil || parent[r] == r {
			return r
		}
		parent[r] = find(parent[r])
		return parent[r]
	}
	byEntry := map[int64]*normalize.Record{}
	for _, r := range order {
		for _, ed := range edges[r] {
			if o, ok := byEntry[ed.e.ID]; ok {
				if a, b := find(o), find(r); a != b {
					parent[b] = a
				}
			} else {
				byEntry[ed.e.ID] = r
			}
		}
	}
	groups := map[*normalize.Record][]*normalize.Record{}
	var roots []*normalize.Record
	for _, r := range order {
		root := find(r)
		if _, ok := groups[root]; !ok {
			roots = append(roots, root)
		}
		groups[root] = append(groups[root], r)
	}

	for _, root := range roots {
		rs := groups[root]
		var es []*db.LedgerEntry
		inGroup := map[int64]bool{}
		certain := true
		var pending []*db.LedgerEntry
		for _, r := range rs {
			for _, ed := range edges[r] {
				certain = certain && ed.strong
				if !inGroup[ed.e.ID] {
					inGroup[ed.e.ID] = true
					es = append(es, ed.e)
				}
			}
			for i := range in.Entries {
				e := &in.Entries[i]
				if !usedEntry[e.ID] && open(e) && e.KeptAt == nil && e.Direction == r.Direction &&
					e.Amount == r.Amount.String() && absDays(e.TxDate, r.Date) <= in.MatchWindowDays {
					pending = append(pending, e)
				}
			}
		}
		sort.Slice(es, func(i, j int) bool { return es[i].ID < es[j].ID })
		if certain && len(pending) == 0 && (len(rs) == 1 && len(es) == 1 || identicalRows(rs, es)) {
			// Own-id records take their own entry first.
			sort.SliceStable(rs, func(i, j int) bool { return own[rs[i]] != nil && own[rs[j]] == nil })
			for _, r := range rs {
				e := own[r]
				if e == nil || usedEntry[e.ID] {
					e = nil
					for _, c := range es {
						if !usedEntry[c.ID] {
							e = c
							break
						}
					}
				}
				if e == nil {
					break // more records than entries: the rest are new
				}
				alias := ""
				if lookup(r.ID) == nil {
					alias = r.ID
				}
				if e.State == StateDeletedInWF || e.State == StateSkippedByUser {
					handleKnown(r, e)
					if alias != "" {
						p.Actions = append(p.Actions, Action{Kind: ActAlias, Rec: r, Entry: e, Alias: alias})
					}
					continue
				}
				usedEntry[e.ID], usedRec[r] = true, true
				seen(e)
				p.Actions = append(p.Actions, Action{Kind: ActRedate, Rec: r, Entry: e, Alias: alias})
			}
			continue
		}
		for _, e := range pending {
			held[e.ID] = true
		}
		for _, r := range rs {
			if e := own[r]; e != nil {
				handleKnown(r, e) // reported as a change of the imported row
				continue
			}
			usedRec[r] = true
			var targets []*db.LedgerEntry
			for _, ed := range edges[r] {
				targets = append(targets, ed.e)
			}
			p.Actions = append(p.Actions, Action{Kind: ActConflict, Rec: r, Targets: targets,
				Reason: "an imported transaction with the same amount is dated a few days earlier or later; the bank may have moved it to this day"})
		}
	}
}

// identicalRows reports whether records and entries all describe one row:
// every record on one day with one description, every entry likewise.
func identicalRows(rs []*normalize.Record, es []*db.LedgerEntry) bool {
	for _, r := range rs[1:] {
		if r.Date != rs[0].Date || normalize.TextKey(*r) != normalize.TextKey(*rs[0]) {
			return false
		}
	}
	t0, ok := textOf(es[0])
	if !ok {
		return false
	}
	for _, e := range es[1:] {
		t, ok := textOf(e)
		if !ok || e.TxDate != es[0].TxDate || normalize.TextKey(t) != normalize.TextKey(t0) {
			return false
		}
	}
	return true
}

// isRebuilt reports whether an entry was rebuilt from its Wealthfolio
// activity, so its description is unknown.
func isRebuilt(e *db.LedgerEntry) bool {
	var r normalize.Record
	return json.Unmarshal([]byte(e.RecordJson), &r) == nil && r.Fingerprint == e.Fingerprint &&
		(r.Rebuilt || (r.EntryReference == "" && !r.Derived))
}

// textOf returns the record an entry was imported from, for comparing
// descriptions. Only a record the entry was written from counts: a rebuilt
// entry has no description, and a "changed" hold keeps the bank's new row.
func textOf(e *db.LedgerEntry) (normalize.Record, bool) {
	var r normalize.Record
	if json.Unmarshal([]byte(e.RecordJson), &r) != nil || r.Fingerprint != e.Fingerprint || r.Rebuilt ||
		(r.EntryReference == "" && !r.Derived) {
		return normalize.Record{}, false
	}
	return r, true
}

var occurrenceSuffix = regexp.MustCompile(`^(r:.*:\d{4}-\d{2}-\d{2}|d:[0-9a-f]+)-\d+$`)

// baseID strips the occurrence suffix of a record ID (§7.1).
func baseID(id string) string {
	if m := occurrenceSuffix.FindStringSubmatch(id); m != nil {
		return m[1]
	}
	return id
}

// narrow reduces pairing candidates: closest date, then equal counterparty.
func narrow(cands []*db.LedgerEntry, r *normalize.Record) []*db.LedgerEntry {
	if len(cands) <= 1 {
		return cands
	}
	best := 1 << 30
	for _, e := range cands {
		best = min(best, absDays(e.TxDate, r.Date))
	}
	var closest []*db.LedgerEntry
	for _, e := range cands {
		if absDays(e.TxDate, r.Date) == best {
			closest = append(closest, e)
		}
	}
	if len(closest) <= 1 || r.CounterpartyNorm == "" {
		return closest
	}
	var same []*db.LedgerEntry
	for _, e := range closest {
		if e.CounterpartyNorm != nil && *e.CounterpartyNorm == r.CounterpartyNorm {
			same = append(same, e)
		}
	}
	if len(same) >= 1 {
		return same
	}
	return closest
}
