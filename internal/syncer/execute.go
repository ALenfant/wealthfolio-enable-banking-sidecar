package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfwrite"
)

// executor applies a plan to Wealthfolio and the ledger (DESIGN.md §8–§9).
type executor struct {
	e          *Engine
	m          db.Mapping
	accountKey string
	ar         *AccountReport
	aliases    map[string]int64 // record ID → entry ID (updated as aliases are added)
	now        time.Time
}

func (x *executor) q() *db.Queries { return x.e.Store.Q }

func (x *executor) run(ctx context.Context, p Plan) error {
	q := x.q()
	for _, id := range p.Seen {
		if err := q.TouchLedgerEntry(ctx, db.TouchLedgerEntryParams{LastSeenAt: ts(x.now), ID: id}); err != nil {
			return err
		}
	}
	for _, id := range p.Revived { // listed again: "kept" or "stale" warnings no longer apply
		if err := q.AcknowledgeIssuesForEntry(ctx, db.AcknowledgeIssuesForEntryParams{AcknowledgedAt: store.Str(ts(x.now)), LedgerEntryID: &id}); err != nil {
			return err
		}
	}
	var creates []Action
	for _, a := range p.Actions {
		var err error
		switch a.Kind {
		case ActCreate:
			creates = append(creates, a)
		case ActPromote:
			err = x.promote(ctx, a)
		case ActUpdatePending:
			err = x.updatePending(ctx, a)
		case ActVoid:
			err = x.void(ctx, a)
		case ActMiss:
			err = q.SetMissedFetches(ctx, db.SetMissedFetchesParams{MissedCompleteFetches: a.Missed, ID: a.Entry.ID})
		case ActConflict:
			err = x.conflict(ctx, a)
		case ActAlias:
			x.ar.Rekeyed++
			err = x.addAlias(ctx, a.Entry, a.Alias)
		case ActRedate:
			err = x.redate(ctx, a)
		}
		if err != nil {
			return err
		}
	}
	return x.create(ctx, creates)
}

// record returns the record of an action (decoded from the ledger for retries).
func (x *executor) record(a Action) (normalize.Record, error) {
	if a.Rec != nil {
		return *a.Rec, nil
	}
	var r normalize.Record
	err := json.Unmarshal([]byte(a.Entry.RecordJson), &r)
	return r, err
}

// --- creates --------------------------------------------------------------------------

type pendingCreate struct {
	rec      normalize.Record
	entry    *db.LedgerEntry
	activity wf.NewActivity
}

func (x *executor) create(ctx context.Context, actions []Action) error {
	var items []pendingCreate
	for _, a := range actions {
		if a.Entry != nil {
			if err := x.addAlias(ctx, a.Entry, a.Alias); err != nil {
				return err
			}
		}
		r, err := x.record(a)
		if err != nil {
			continue // undecodable retry record: leave the entry as is
		}
		items = append(items, pendingCreate{rec: r, entry: a.Entry})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].rec.Date != items[j].rec.Date {
			return items[i].rec.Date < items[j].rec.Date
		}
		return items[i].rec.ID < items[j].rec.ID
	})

	var valid []pendingCreate
	for _, it := range items {
		act, verr := buildActivity(x.m, x.accountKey, it.rec)
		if verr != nil {
			x.ar.Invalid++
			id, err := x.saveID(ctx, it.entry, it.rec, StateInvalid, nil)
			if err != nil {
				return err
			}
			if it.entry == nil { // raise the issue once, not on every retry
				x.e.issue(ctx, "invalid", x.m.BankAccountID, &id, map[string]string{"record": it.rec.ID, "reason": verr.Error()})
			}
			continue
		}
		it.activity = act
		valid = append(valid, it)
	}

	keys := make([]string, len(valid))
	for i, it := range valid {
		keys[i] = it.activity.IdempotencyKey
	}
	existing := map[string]string{}
	if len(keys) > 0 {
		var err error
		if existing, err = x.e.WF.CheckDuplicates(ctx, keys); err != nil {
			return fmt.Errorf("check duplicates: %w", err)
		}
	}
	for _, it := range valid {
		if id, ok := existing[it.activity.IdempotencyKey]; ok {
			if err := x.confirmExisting(ctx, it, id); err != nil {
				return err
			}
			continue
		}
		created, cerr := x.e.W.Create(ctx, wfwrite.CreateFromBank, it.activity)
		var dup *wf.DuplicateError
		switch {
		case cerr == nil:
			x.ar.Created++
			if err := x.save(ctx, it.entry, it.rec, StateWritten, &created.ID); err != nil {
				return err
			}
		case errors.As(cerr, &dup):
			if err := x.confirmExisting(ctx, it, dup.ActivityID); err != nil {
				return err
			}
		default:
			x.ar.WriteFailed++
			if err := x.save(ctx, it.entry, it.rec, StateWriteFailed, nil); err != nil {
				return err
			}
			x.e.log().Warn("write failed", "bank_account", x.m.BankAccountID, "error", cerr)
		}
	}
	return nil
}

// confirmExisting records an activity that already holds our key, after
// checking it belongs to the mapped account. The writer adopts it: what it
// knows of the activity wins, and an activity it cannot prove untouched is
// the user's.
func (x *executor) confirmExisting(ctx context.Context, it pendingCreate, activityID string) error {
	res, err := x.e.W.Adopt(ctx, activityID)
	if err != nil {
		return err
	}
	act := res.Activity
	if res.Outcome == wfwrite.Gone || act.AccountID != x.m.WfAccountID {
		x.ar.Conflicts++
		id, err := x.saveID(ctx, it.entry, it.rec, StateConflict, nil)
		if err != nil {
			return err
		}
		x.e.issue(ctx, "conflict", x.m.BankAccountID, &id, map[string]string{"record": it.rec.ID,
			"reason": "the idempotency key is held by an activity in another or archived account"})
		return nil
	}
	x.ar.Confirmed++
	if it.entry == nil {
		// The activity predates this entry (its history was forgotten, or a
		// run stopped after writing it), so the entry takes the age a rebuilt
		// one would have, not now.
		_, err := x.insertEntry(ctx, it.rec, StateConfirmed, &act.ID, rebuiltFirstSeen(it.rec.Date, ts(x.now)))
		return err
	}
	return x.save(ctx, it.entry, it.rec, StateConfirmed, &act.ID)
}

// save inserts a new ledger entry or updates an existing one.
func (x *executor) save(ctx context.Context, entry *db.LedgerEntry, r normalize.Record, state string, wfID *string) error {
	_, err := x.saveID(ctx, entry, r, state, wfID)
	return err
}

// saveID is save returning the entry id; a new entry is first seen now.
func (x *executor) saveID(ctx context.Context, entry *db.LedgerEntry, r normalize.Record, state string, wfID *string) (int64, error) {
	if entry == nil {
		return x.insertEntry(ctx, r, state, wfID, ts(x.now))
	}
	recJSON, err := json.Marshal(r)
	if err != nil {
		return 0, err
	}
	status := wf.StatusPosted
	if !r.Booked() {
		status = wf.StatusPending
	}
	return entry.ID, x.q().UpdateLedgerEntry(ctx, db.UpdateLedgerEntryParams{
		WfActivityID: wfID, Status: status, State: state, Fingerprint: r.Fingerprint, TxDate: r.Date,
		Amount: r.Amount.String(), Direction: r.Direction, CounterpartyNorm: store.Str(r.CounterpartyNorm),
		RecordJson: string(recJSON), ID: entry.ID,
	})
}

// insertEntry records a new ledger entry first seen at firstSeen.
func (x *executor) insertEntry(ctx context.Context, r normalize.Record, state string, wfID *string, firstSeen string) (int64, error) {
	recJSON, err := json.Marshal(r)
	if err != nil {
		return 0, err
	}
	status := wf.StatusPosted
	if !r.Booked() {
		status = wf.StatusPending
	}
	return x.q().InsertLedgerEntry(ctx, db.InsertLedgerEntryParams{
		BankAccountID: x.m.BankAccountID, RecordID: r.ID, WfActivityID: wfID,
		SourceRecordID: normalize.SourceRecordID(x.accountKey, r.ID), Status: status, State: state,
		Fingerprint: r.Fingerprint, TxDate: r.Date, Amount: r.Amount.String(), Direction: r.Direction,
		CounterpartyNorm: store.Str(r.CounterpartyNorm), FirstSeenAt: firstSeen, LastSeenAt: ts(x.now),
		RecordJson: string(recJSON),
	})
}

// --- updates (promote, pending changes, voids) -----------------------------------------

// reread fetches the entry's current activity. It returns nil (and marks the
// entry deleted_in_wf) when the user deleted it.
func (x *executor) reread(ctx context.Context, e *db.LedgerEntry) (*wf.ActivityDetails, error) {
	if e.WfActivityID == nil {
		return nil, nil
	}
	act, err := x.e.WF.GetActivity(ctx, *e.WfActivityID)
	if errors.Is(err, wf.ErrNotFound) {
		x.ar.DeletedInWF++
		return nil, x.setState(ctx, e, StateDeletedInWF, e.Status)
	}
	return act, err
}

// linked reports whether an activity is one side of a linked transfer, whose
// type Wealthfolio keeps until it is unlinked.
func linked(act *wf.ActivityDetails) bool {
	return act.SourceGroupID != nil && *act.SourceGroupID != ""
}

func (x *executor) setState(ctx context.Context, e *db.LedgerEntry, state, status string) error {
	return x.q().UpdateLedgerEntry(ctx, db.UpdateLedgerEntryParams{
		WfActivityID: e.WfActivityID, Status: status, State: state, Fingerprint: e.Fingerprint, TxDate: e.TxDate,
		Amount: e.Amount, Direction: e.Direction, CounterpartyNorm: e.CounterpartyNorm,
		RecordJson: e.RecordJson, ID: e.ID,
	})
}

// recordIDs lists every bank ID known for an entry, plus a new alias.
func (x *executor) recordIDs(e *db.LedgerEntry, alias string) []string {
	ids := []string{e.RecordID}
	for rid, eid := range x.aliases {
		if eid == e.ID && rid != e.RecordID {
			ids = append(ids, rid)
		}
	}
	if alias != "" && alias != e.RecordID {
		if _, known := x.aliases[alias]; !known {
			ids = append(ids, alias)
		}
	}
	sort.Strings(ids[1:])
	return ids
}

// bankWrite moves an entry's activity towards the bank's record through the
// writer (DESIGN.md §8.3): on an activity the user touched, only what the
// intent permits changes, and an amount or date left as the user has it is
// reported. ok is false when nothing was recorded (the activity is gone, or
// the write did not happen and is retried next run).
func (x *executor) bankWrite(ctx context.Context, a Action, in wfwrite.Intent, r normalize.Record, status string) (res wfwrite.Result, ok bool, err error) {
	notes := normalize.Notes(r)
	amount := r.Amount
	t := wfwrite.Target{Notes: &notes, Day: r.Date, Amount: &amount, Status: status, Location: x.e.Location,
		EnableBanking: metadataMap(x.accountKey, r, x.recordIDs(a.Entry, a.Alias))}
	if typ, err := activityType(x.m, r); err == nil {
		t.Type = typ
	}
	if a.ForceDate {
		in = wfwrite.UserMoveDate
	}
	res, err = x.e.W.Update(ctx, in, *a.Entry.WfActivityID, t, wfwrite.Options{})
	if err != nil {
		return res, false, err
	}
	switch res.Outcome {
	case wfwrite.Gone:
		x.ar.DeletedInWF++
		return res, false, x.setState(ctx, a.Entry, StateDeletedInWF, a.Entry.Status)
	case wfwrite.Written, wfwrite.Unchanged:
		if res.Touched {
			x.ar.UserEdited++
		}
		return res, true, nil
	case wfwrite.Refused:
		x.ar.WriteFailed++
		x.issueOnceForEntry(ctx, IssueWriteRefused, a.Entry.ID, map[string]string{"record": r.ID,
			"reason": "this change was not written to Wealthfolio because it would remove what you set there: " + errText(res.Err)})
		return res, false, nil
	default:
		x.ar.WriteFailed++
		x.e.log().Warn("write not applied", "bank_account", x.m.BankAccountID, "intent", in, "outcome", res.Outcome, "error", res.Err)
		return res, false, nil
	}
}

// reportKept raises the economics issue for a bank change left out because
// the user touched the activity.
func (x *executor) reportKept(ctx context.Context, a Action, r normalize.Record, res wfwrite.Result) {
	if !res.Touched || !(slices.Contains(res.Dropped, wfwrite.Amount) || slices.Contains(res.Dropped, wfwrite.Date) || res.StatusKept) {
		return
	}
	what := "Only its status was updated."
	if res.Outcome != wfwrite.Written {
		what = "It was left as is."
	}
	x.e.issue(ctx, "economics", x.m.BankAccountID, &a.Entry.ID, map[string]string{"record": r.ID,
		"reason": fmt.Sprintf("you edited this activity in Wealthfolio; the bank now reports %s on %s. %s", r.Amount, r.Date, what)})
}

func (x *executor) issueOnceForEntry(ctx context.Context, kind string, entryID int64, detail map[string]string) {
	if open, err := x.q().OpenIssueExistsForEntry(ctx, db.OpenIssueExistsForEntryParams{Kind: kind, LedgerEntryID: &entryID}); err == nil && open {
		return
	}
	x.e.issue(ctx, kind, x.m.BankAccountID, &entryID, detail)
}

func errText(err error) string {
	if err == nil {
		return "unknown reason"
	}
	return err.Error()
}

func (x *executor) addAlias(ctx context.Context, e *db.LedgerEntry, alias string) error {
	if alias == "" || alias == e.RecordID {
		return nil
	}
	x.aliases[alias] = e.ID
	return x.q().InsertLedgerAlias(ctx, db.InsertLedgerAliasParams{BankAccountID: x.m.BankAccountID, RecordID: alias, LedgerEntryID: e.ID})
}

func (x *executor) promote(ctx context.Context, a Action) error {
	if a.Entry.WfActivityID == nil {
		return nil
	}
	res, ok, err := x.bankWrite(ctx, a, wfwrite.BookPending, *a.Rec, wf.StatusPosted)
	if err != nil || !ok {
		return err
	}
	x.reportKept(ctx, a, *a.Rec, res)
	x.ar.Promoted++
	if err := x.addAlias(ctx, a.Entry, a.Alias); err != nil {
		return err
	}
	return x.save(ctx, a.Entry, *a.Rec, StateWritten, a.Entry.WfActivityID)
}

// redate moves an imported activity to the day the bank moved its row to,
// unless the user touched it (the difference is then only reported).
func (x *executor) redate(ctx context.Context, a Action) error {
	if a.Entry.WfActivityID == nil {
		return nil
	}
	res, ok, err := x.bankWrite(ctx, a, wfwrite.MoveDate, *a.Rec, wf.StatusPosted)
	if err != nil || !ok {
		return err
	}
	x.reportKept(ctx, a, *a.Rec, res)
	if !res.Touched || a.ForceDate {
		x.ar.Redated++
	}
	if err := x.addAlias(ctx, a.Entry, a.Alias); err != nil {
		return err
	}
	return x.save(ctx, a.Entry, *a.Rec, StateWritten, a.Entry.WfActivityID)
}

func (x *executor) updatePending(ctx context.Context, a Action) error {
	if a.Entry.WfActivityID == nil {
		return nil
	}
	res, ok, err := x.bankWrite(ctx, a, wfwrite.UpdatePending, *a.Rec, wf.StatusPending)
	if err != nil || !ok {
		return err
	}
	if res.Touched && res.Outcome != wfwrite.Written {
		// A pending row the user touched is never rewritten; the change is
		// reported once, and the entry keeps its record.
		if a.Entry.Fingerprint != a.Rec.Fingerprint {
			x.e.issue(ctx, "economics", x.m.BankAccountID, &a.Entry.ID, map[string]string{"record": a.Rec.ID,
				"reason": "a pending transaction you edited in Wealthfolio changed at the bank; it was left as is"})
		}
		if err := x.addAlias(ctx, a.Entry, a.Alias); err != nil {
			return err
		}
		return x.q().UpdateLedgerEntry(ctx, db.UpdateLedgerEntryParams{
			WfActivityID: a.Entry.WfActivityID, Status: a.Entry.Status, State: a.Entry.State,
			Fingerprint: a.Rec.Fingerprint, TxDate: a.Entry.TxDate, Amount: a.Entry.Amount, Direction: a.Entry.Direction,
			CounterpartyNorm: a.Entry.CounterpartyNorm, RecordJson: a.Entry.RecordJson, ID: a.Entry.ID,
		})
	}
	x.ar.PendingUpd++
	if err := x.addAlias(ctx, a.Entry, a.Alias); err != nil {
		return err
	}
	return x.save(ctx, a.Entry, *a.Rec, StateWritten, a.Entry.WfActivityID)
}

func (x *executor) void(ctx context.Context, a Action) error {
	q := x.q()
	if err := q.SetMissedFetches(ctx, db.SetMissedFetchesParams{MissedCompleteFetches: a.Missed, ID: a.Entry.ID}); err != nil {
		return err
	}
	if a.Entry.WfActivityID == nil {
		return nil
	}
	res, err := x.e.W.Update(ctx, wfwrite.VoidFromBank, *a.Entry.WfActivityID, wfwrite.Target{Status: wf.StatusVoid, Location: x.e.Location}, wfwrite.Options{})
	if err != nil {
		return err
	}
	switch {
	case res.Outcome == wfwrite.Gone:
		x.ar.DeletedInWF++
		return x.setState(ctx, a.Entry, StateDeletedInWF, a.Entry.Status)
	case res.Outcome == wfwrite.Unchanged && res.Touched:
		// The user's version wins: the row is kept, no longer voided or used
		// to widen the fetch window, until the bank lists it again (§9.3).
		x.ar.UserEdited++
		if err := q.SetKept(ctx, db.SetKeptParams{KeptAt: store.Str(ts(x.now)), ID: a.Entry.ID}); err != nil {
			return err
		}
		x.e.issue(ctx, "pending_kept", x.m.BankAccountID, &a.Entry.ID, map[string]string{"record": a.Entry.RecordID,
			"reason": "the bank no longer lists this pending transaction, but you edited it in Wealthfolio; it was kept as is"})
		return nil
	case res.Outcome == wfwrite.Written || res.Outcome == wfwrite.Unchanged:
		x.ar.Voided++
		return x.setState(ctx, a.Entry, StateVoided, wf.StatusVoid)
	}
	x.ar.WriteFailed++
	x.e.log().Warn("void not applied", "bank_account", x.m.BankAccountID, "outcome", res.Outcome, "error", res.Err)
	return nil
}

// userVoid voids an entry's activity because the user asked for it in
// Issues, whether or not they edited it.
func (x *executor) userVoid(ctx context.Context, en *db.LedgerEntry) error {
	if en.WfActivityID == nil {
		return errors.New("the activity is no longer in Wealthfolio")
	}
	res, err := x.e.W.Update(ctx, wfwrite.UserVoid, *en.WfActivityID, wfwrite.Target{Status: wf.StatusVoid, Location: x.e.Location}, wfwrite.Options{})
	if err != nil {
		return err
	}
	switch res.Outcome {
	case wfwrite.Gone:
		x.ar.DeletedInWF++
		if err := x.setState(ctx, en, StateDeletedInWF, en.Status); err != nil {
			return err
		}
		return errors.New("the activity is no longer in Wealthfolio")
	case wfwrite.Written, wfwrite.Unchanged:
		x.ar.Voided++
		return x.setState(ctx, en, StateVoided, wf.StatusVoid)
	}
	return errors.New("Wealthfolio did not take the update; try again")
}

func (x *executor) conflict(ctx context.Context, a Action) error {
	x.ar.Conflicts++
	if a.Entry != nil { // known row whose economics changed: keep the new record for resolution
		recJSON, err := json.Marshal(a.Rec)
		if err != nil {
			return err
		}
		if err := x.q().UpdateLedgerEntry(ctx, db.UpdateLedgerEntryParams{
			WfActivityID: a.Entry.WfActivityID, Status: a.Entry.Status, State: StateConflict, Fingerprint: a.Entry.Fingerprint,
			TxDate: a.Entry.TxDate, Amount: a.Entry.Amount, Direction: a.Entry.Direction, CounterpartyNorm: a.Entry.CounterpartyNorm, RecordJson: string(recJSON), ID: a.Entry.ID,
		}); err != nil {
			return err
		}
		x.e.issue(ctx, "changed", x.m.BankAccountID, &a.Entry.ID, map[string]string{"record": a.Rec.ID, "reason": a.Reason})
		return nil
	}
	id, err := x.saveID(ctx, nil, *a.Rec, StateConflict, nil) // held record: pins the checkpoint
	if err != nil {
		return err
	}
	if a.Target != nil {
		x.e.issue(ctx, IssueLookalike, x.m.BankAccountID, &id, map[string]string{"record": a.Rec.ID, "reason": a.Reason,
			"target": fmt.Sprint(a.Target.ID), "target_record": a.Target.RecordID})
		return nil
	}
	if len(a.Targets) > 0 {
		ids := make([]string, len(a.Targets))
		for i, t := range a.Targets {
			ids[i] = fmt.Sprint(t.ID)
		}
		x.e.issue(ctx, IssueRedate, x.m.BankAccountID, &id, map[string]string{"record": a.Rec.ID, "reason": a.Reason,
			"targets": strings.Join(ids, ",")})
		return nil
	}
	x.e.issue(ctx, "ambiguous", x.m.BankAccountID, &id, map[string]string{"record": a.Rec.ID, "reason": a.Reason})
	return nil
}

func decimalEqual(a, b string) bool {
	da, err1 := parseDecimal(a)
	db, err2 := parseDecimal(b)
	return err1 == nil && err2 == nil && da.Equal(db)
}

func parseDecimal(s string) (decimal.Decimal, error) { return decimal.NewFromString(s) }
