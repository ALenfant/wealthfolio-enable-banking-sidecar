package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfwrite"
)

// Resolution actions offered on the Issues page.
const (
	ResolveSkip   = "skip"   // never import this record; releases the checkpoint
	ResolveCreate = "create" // held record: import it as a new activity
	ResolveMatch  = "match"  // held record: it is this pending row (target)
	ResolveAccept = "accept" // changed row: apply the bank's version
	// ResolveAcceptRemoveSplits is ResolveAccept after the user confirmed
	// that the bank's amount deletes the activity's category splits.
	ResolveAcceptRemoveSplits = "accept_remove_splits"
	ResolveKeep               = "keep"   // changed row: keep Wealthfolio's version
	ResolveSame               = "same"   // lookalike: it is this already imported activity (target)
	ResolveRedate             = "redate" // held record: it is this imported row, moved by the bank (target)

	ResolveVoidPending = "void"         // open pending row: void it now
	ResolveKeepPending = "keep_pending" // open pending row: keep it as is, stop tracking it
)

// MatchCandidates lists the open pending entries a held record could be.
func (e *Engine) MatchCandidates(ctx context.Context, entryID int64) ([]db.LedgerEntry, error) {
	q := e.Store.Q
	held, err := q.GetLedgerEntry(ctx, entryID)
	if err != nil {
		return nil, err
	}
	entries, err := q.ListLedgerEntries(ctx, held.BankAccountID)
	if err != nil {
		return nil, err
	}
	var out []db.LedgerEntry
	for _, en := range entries {
		if en.ID != held.ID && open(&en) && en.Direction == held.Direction && absDays(en.TxDate, held.TxDate) <= max(e.TuningNow().MatchWindowDays, 2) {
			out = append(out, en)
		}
	}
	return out, nil
}

// Resolve applies the user's decision on an unresolved ledger entry, then
// acknowledges its issues. It holds the run lease.
func (e *Engine) Resolve(ctx context.Context, entryID int64, action string, targetID int64) error {
	ctx, release, err := e.acquireLease(ctx)
	if err != nil {
		return err
	}
	defer release()
	q := e.Store.Q
	en, err := q.GetLedgerEntry(ctx, entryID)
	if err != nil {
		return fmt.Errorf("record not found: %w", err)
	}
	m, err := q.GetMapping(ctx, en.BankAccountID)
	if err != nil {
		return fmt.Errorf("the bank account is no longer mapped: %w", err)
	}
	acct, err := q.GetBankAccount(ctx, en.BankAccountID)
	if err != nil {
		return err
	}
	var rec normalize.Record
	if err := json.Unmarshal([]byte(en.RecordJson), &rec); err != nil {
		return fmt.Errorf("stored record unreadable: %w", err)
	}
	if err := e.WF.Login(ctx); err != nil {
		return err
	}
	e.WF.UseProfile(deref(m.WfProfileID))
	ar := &AccountReport{Skipped: map[string]int{}}
	aliasRows, err := q.ListAliases(ctx, m.BankAccountID)
	if err != nil {
		return err
	}
	aliases := map[string]int64{}
	for _, a := range aliasRows {
		aliases[a.RecordID] = a.LedgerEntryID
	}
	x := &executor{e: e, m: m, accountKey: normalize.AccountKey(acct.IdentificationHash, m.Currency), ar: ar, aliases: aliases, now: e.now()}

	unresolvedOnly := func() error {
		if !unresolved(en.State) {
			return errors.New("this record is no longer waiting for a decision")
		}
		return nil
	}
	switch action {
	case ResolveSkip:
		if err := unresolvedOnly(); err != nil {
			return err
		}
		err = x.setState(ctx, &en, StateSkippedByUser, en.Status)
	case ResolveCreate:
		if en.State != StateConflict || en.WfActivityID != nil {
			return errors.New("only held records can be created as new")
		}
		err = x.create(ctx, []Action{{Kind: ActCreate, Entry: &en}})
		if err == nil && ar.Created+ar.Confirmed == 0 {
			err = errors.New("the activity could not be created; see the run log")
		}
	case ResolveMatch:
		if en.State != StateConflict || en.WfActivityID != nil {
			return errors.New("only held records can be matched")
		}
		target, terr := q.GetLedgerEntry(ctx, targetID)
		if terr != nil || target.BankAccountID != en.BankAccountID || !open(&target) {
			return errors.New("choose one of the pending transactions listed")
		}
		// Update Wealthfolio first; the held record is only removed (it becomes
		// an alias of the target) once that succeeded.
		kind := ActUpdatePending
		if rec.Booked() {
			kind = ActPromote
		}
		a := Action{Kind: kind, Rec: &rec, Entry: &target, Alias: rec.ID}
		if kind == ActPromote {
			err = x.promote(ctx, a)
		} else {
			err = x.updatePending(ctx, a)
		}
		if err != nil {
			return err
		}
		if ar.WriteFailed > 0 || ar.DeletedInWF > 0 {
			return errors.New("the Wealthfolio activity could not be updated; nothing was changed, try again")
		}
		return e.Store.Tx(ctx, func(tq *db.Queries) error {
			if err := tq.DeleteLedgerEntry(ctx, en.ID); err != nil {
				return err
			}
			if err := tq.InsertLedgerAlias(ctx, db.InsertLedgerAliasParams{BankAccountID: en.BankAccountID, RecordID: rec.ID, LedgerEntryID: target.ID}); err != nil {
				return err
			}
			return tq.AcknowledgeIssuesForEntry(ctx, db.AcknowledgeIssuesForEntryParams{
				AcknowledgedAt: store.Str(ts(e.now())), LedgerEntryID: &en.ID})
		})
	case ResolveSame:
		if en.State != StateConflict || en.WfActivityID != nil {
			return errors.New("only held records can be matched")
		}
		target, terr := q.GetLedgerEntry(ctx, targetID)
		if terr != nil || target.ID == en.ID || target.BankAccountID != en.BankAccountID || target.Status != wf.StatusPosted ||
			(target.State != StateWritten && target.State != StateConfirmed) || target.Fingerprint != rec.Fingerprint {
			return errors.New("this transaction does not match the imported one any more; create it as new instead")
		}
		if act, rerr := x.reread(ctx, &target); rerr != nil {
			return rerr
		} else if act == nil {
			return errors.New("the imported activity is no longer in Wealthfolio; create this transaction as new instead")
		}
		// The bank renamed the transaction: its new id becomes an alias of
		// the imported entry. Nothing is written to Wealthfolio.
		return e.Store.Tx(ctx, func(tq *db.Queries) error {
			if err := tq.DeleteLedgerEntry(ctx, en.ID); err != nil {
				return err
			}
			if err := tq.InsertLedgerAlias(ctx, db.InsertLedgerAliasParams{BankAccountID: en.BankAccountID, RecordID: rec.ID, LedgerEntryID: target.ID}); err != nil {
				return err
			}
			return tq.AcknowledgeIssuesForEntry(ctx, db.AcknowledgeIssuesForEntryParams{
				AcknowledgedAt: store.Str(ts(e.now())), LedgerEntryID: &en.ID})
		})
	case ResolveRedate:
		if en.State != StateConflict || en.WfActivityID != nil {
			return errors.New("only held records can be matched")
		}
		target, terr := q.GetLedgerEntry(ctx, targetID)
		if terr != nil || target.ID == en.ID || target.BankAccountID != en.BankAccountID || target.Status != wf.StatusPosted ||
			(target.State != StateWritten && target.State != StateConfirmed) || !redatable(&rec, &target) {
			return errors.New("choose one of the imported transactions listed")
		}
		// Move the activity first; the held record is only removed (it becomes
		// an alias of the target) once that succeeded. The user asked for the
		// move: the date changes even if they edited the activity.
		if act, rerr := x.reread(ctx, &target); rerr != nil {
			return rerr
		} else if act == nil {
			return errors.New("the imported activity is no longer in Wealthfolio; create this transaction as new instead")
		}
		if err := x.redate(ctx, Action{Kind: ActRedate, Rec: &rec, Entry: &target, Alias: rec.ID, ForceDate: true}); err != nil {
			return err
		}
		if ar.WriteFailed > 0 || ar.DeletedInWF > 0 {
			return errors.New("the Wealthfolio activity could not be updated; nothing was changed, try again")
		}
		return e.Store.Tx(ctx, func(tq *db.Queries) error {
			if err := tq.DeleteLedgerEntry(ctx, en.ID); err != nil {
				return err
			}
			if err := tq.InsertLedgerAlias(ctx, db.InsertLedgerAliasParams{BankAccountID: en.BankAccountID, RecordID: rec.ID, LedgerEntryID: target.ID}); err != nil {
				return err
			}
			return tq.AcknowledgeIssuesForEntry(ctx, db.AcknowledgeIssuesForEntryParams{
				AcknowledgedAt: store.Str(ts(e.now())), LedgerEntryID: &en.ID})
		})
	case ResolveVoidPending, ResolveKeepPending:
		if !open(&en) {
			return errors.New("only open pending transactions can be voided or kept")
		}
		// Only rows the bank can no longer vouch for: kept after vanishing, or
		// older than its horizon. A row it lists again is synced normally.
		if horizon := day(e.today().AddDate(0, 0, -horizonDays)); en.KeptAt == nil && en.TxDate >= horizon {
			return errors.New("the bank lists this transaction again; it is synced normally now")
		}
		if action == ResolveKeepPending {
			err = q.SetKept(ctx, db.SetKeptParams{KeptAt: store.Str(ts(e.now())), ID: en.ID})
			break
		}
		// The user asked for it: void even if they edited the row.
		err = x.userVoid(ctx, &en)
	case ResolveAccept, ResolveAcceptRemoveSplits:
		if en.State != StateConflict || en.WfActivityID == nil {
			return errors.New("only changed imported rows can take the bank's version")
		}
		status := wf.StatusPosted
		if !rec.Booked() {
			status = wf.StatusPending
		}
		// The user asked for the bank's figures: amount, date and status. On
		// a row they touched, their notes, type and categories stay.
		notes, amount := normalize.Notes(rec), rec.Amount
		t := wfwrite.Target{Notes: &notes, Day: rec.Date, Amount: &amount, Status: status, Location: e.Location,
			EnableBanking: metadataMap(x.accountKey, rec, x.recordIDs(&en, ""))}
		if typ, terr := activityType(x.m, rec); terr == nil {
			t.Type = typ
		}
		res, uerr := e.W.Update(ctx, wfwrite.UserBankFigures, *en.WfActivityID, t,
			wfwrite.Options{RemoveSplits: action == ResolveAcceptRemoveSplits})
		if uerr != nil {
			return uerr
		}
		var splits *wfwrite.SplitsError
		switch {
		case res.Outcome == wfwrite.Gone:
			return errors.New("the Wealthfolio activity is gone")
		case res.Outcome == wfwrite.Refused && errors.As(res.Err, &splits):
			x.issueOnceForEntry(ctx, IssueWriteRefused, en.ID, map[string]string{"record": rec.ID,
				"splits": strconv.Itoa(splits.N), "reason": splits.Error() + "; confirm below to delete them"})
			return fmt.Errorf("nothing was changed: %v. Confirm it on the new issue if that is what you want", splits)
		case res.Outcome == wfwrite.Refused:
			return fmt.Errorf("not written, to keep what you set in Wealthfolio: %v", res.Err)
		case res.Outcome == wfwrite.Written || res.Outcome == wfwrite.Unchanged:
		default:
			return errors.New("Wealthfolio did not take the update; try again")
		}
		err = x.save(ctx, &en, rec, StateWritten, en.WfActivityID)
	case ResolveKeep:
		if en.State != StateConflict || en.WfActivityID == nil {
			return errors.New("only changed imported rows can be kept")
		}
		// The activity is the user's from now on, and the bank's version is
		// remembered as seen, so it is not reported again.
		if err := e.W.MarkUserKept(ctx, *en.WfActivityID); err != nil {
			return err
		}
		err = x.save(ctx, &en, rec, StateWritten, en.WfActivityID)
	default:
		return fmt.Errorf("unknown action %q", action)
	}
	if err != nil {
		return err
	}
	return q.AcknowledgeIssuesForEntry(ctx, db.AcknowledgeIssuesForEntryParams{
		AcknowledgedAt: store.Str(ts(e.now())), LedgerEntryID: &en.ID})
}
