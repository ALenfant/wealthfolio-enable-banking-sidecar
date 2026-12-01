package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfwrite"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

// Account-level issues the user can confirm from the Issues page; each sets a
// one-shot override used (and cleared) by the account's next sync.
const (
	IssueVanishGuard  = "vanish_guard"  // many imported activities vanished from Wealthfolio
	IssueBreaker      = "breaker"       // too many new rows in an already-read period
	IssueLookalike    = "lookalike"     // new row identical to an imported one whose id vanished
	IssueHistoryEmpty = "history_empty" // a first import over a long period returned nothing
	IssueRedate       = "redate"        // new row that may be an imported one the bank moved to another day
	IssueWriteRefused = "write_refused" // a change the writer refused because it would remove the user's data
)

// detailValue reads one key of an issue's detail JSON.
func detailValue(detailJSON, key string) string {
	var m map[string]string
	_ = json.Unmarshal([]byte(detailJSON), &m)
	return m[key]
}

// Confirmable reports whether an issue kind has a confirmation action.
func Confirmable(kind string) bool {
	return kind == IssueVanishGuard || kind == IssueBreaker || kind == IssueHistoryEmpty
}

// ConfirmIssue applies the user's confirmation of an account-level issue:
// "yes, I deleted those activities", "these rows are genuine, import them" or
// "this account really has no transactions".
func (e *Engine) ConfirmIssue(ctx context.Context, issueID int64) error {
	q := e.Store.Q
	is, err := q.GetIssue(ctx, issueID)
	if err != nil {
		return fmt.Errorf("issue not found: %w", err)
	}
	if is.BankAccountID == nil || is.AcknowledgedAt != nil {
		return errors.New("this issue is no longer waiting for a confirmation")
	}
	id := *is.BankAccountID
	return e.Store.Tx(ctx, func(tq *db.Queries) error {
		switch is.Kind {
		case IssueVanishGuard:
			err = tq.SetOverrideVanish(ctx, db.SetOverrideVanishParams{OverrideVanish: 1, BankAccountID: id})
		case IssueBreaker:
			err = tq.SetOverrideBreaker(ctx, db.SetOverrideBreakerParams{OverrideBreaker: 1, BankAccountID: id})
		case IssueHistoryEmpty: // "the account really has no transactions"
			now := ts(e.now())
			err = tq.SetBackfillDone(ctx, db.SetBackfillDoneParams{BackfillDoneAt: &now, UpdatedAt: now, BankAccountID: id})
		default:
			return fmt.Errorf("issues of kind %q cannot be confirmed", is.Kind)
		}
		if err != nil {
			return err
		}
		return tq.AcknowledgeIssue(ctx, db.AcknowledgeIssueParams{AcknowledgedAt: store.Str(ts(e.now())), ID: issueID})
	})
}

// ForgetAccount deletes the local history of a bank account (ledger, aliases,
// open issues): its activities stay in Wealthfolio, but the sidecar no longer
// knows it imported them. Used to map it to another Wealthfolio account.
func (e *Engine) ForgetAccount(ctx context.Context, bankAccountID int64) error {
	ctx, release, err := e.acquireLease(ctx)
	if err != nil {
		return err
	}
	defer release()
	return e.forget(ctx, bankAccountID)
}

// forget clears an account's local history; the caller holds the lease.
func (e *Engine) forget(ctx context.Context, bankAccountID int64) error {
	now := ts(e.now())
	return e.Store.Tx(ctx, func(tq *db.Queries) error {
		if err := tq.DeleteAccountAliases(ctx, bankAccountID); err != nil {
			return err
		}
		if err := tq.DeleteAccountLedger(ctx, bankAccountID); err != nil {
			return err
		}
		id := bankAccountID
		if err := tq.AcknowledgeAccountIssues(ctx, db.AcknowledgeAccountIssuesParams{AcknowledgedAt: &now, BankAccountID: &id}); err != nil {
			return err
		}
		if err := tq.SetLedgerAccount(ctx, db.SetLedgerAccountParams{LedgerWfAccountID: nil, ID: bankAccountID}); err != nil {
			return err
		}
		return tq.ResetMappingProgress(ctx, db.ResetMappingProgressParams{UpdatedAt: now, BankAccountID: bankAccountID})
	})
}

// UndoResult describes an undo of one bank account's imports.
type UndoResult struct {
	Delete          int    // activities that would be (or were to be) deleted
	KeptEdited      int    // activities the user edited (or not provably untouched), kept unless includeEdited
	KeptCategorized int    // activities the user categorised, split or tagged, kept unless includeEdited
	KeptUnknown     int    // activities Spending cannot vouch for, kept unless includeEdited
	KeptUnreadable  int    // activities that could not be re-read: kept
	KeptLinked      int    // linked to other activities or retyped: always kept
	Deleted         int    // activities actually deleted
	From, To        string // date range of the activities to delete
}

// count records why the writer kept an activity.
func (r *UndoResult) count(kept string) {
	switch kept {
	case wfwrite.KeptLinked:
		r.KeptLinked++
	case wfwrite.KeptCategorised:
		r.KeptCategorized++
	case wfwrite.KeptUnknown:
		r.KeptUnknown++
	default:
		r.KeptEdited++
	}
}

// Undo removes the activities the sidecar imported for a bank account from
// its Wealthfolio account and resets the account's sync state, so the next
// import starts over (with a preview). Activities the user edited since the
// import are kept unless includeEdited; manual activities are never touched.
// Without apply it only reports what it would delete.
func (e *Engine) Undo(ctx context.Context, bankAccountID int64, apply, includeEdited bool) (*UndoResult, error) {
	ctx, release, err := e.acquireLease(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	q := e.Store.Q
	m, err := q.GetMapping(ctx, bankAccountID)
	if err != nil {
		return nil, fmt.Errorf("bank account %d is not mapped: %w", bankAccountID, err)
	}
	acct, err := q.GetBankAccount(ctx, bankAccountID)
	if err != nil {
		return nil, err
	}
	prefix := "eb:" + normalize.ShortAccount(normalize.AccountKey(acct.IdentificationHash, m.Currency)) + ":"
	entries, err := q.ListLedgerEntries(ctx, bankAccountID)
	if err != nil {
		return nil, err
	}
	written := map[string]db.LedgerEntry{} // activity id → entry
	for _, en := range entries {
		if en.WfActivityID != nil {
			written[*en.WfActivityID] = en
		}
	}
	if err := e.WF.Login(ctx); err != nil {
		return nil, err
	}
	e.WF.UseProfile(deref(m.WfProfileID))
	rows, err := e.WF.SearchAll(ctx, wf.SearchRequest{AccountIDFilter: []string{m.WfAccountID}})
	if err != nil {
		return nil, err
	}
	res := &UndoResult{}
	var targets []string
	kept := map[string]bool{}
	for _, row := range rows {
		if row.SourceSystem == nil || *row.SourceSystem != "ENABLE_BANKING" || row.SourceRecordID == nil ||
			!strings.HasPrefix(*row.SourceRecordID, prefix) {
			continue // manual, another source, or another bank account
		}
		// The writer keeps anything that may be the user's: linked or
		// retyped rows always; edited, categorised or unknown ones unless
		// includeEdited.
		check, err := e.W.UndoCheck(ctx, row.ID, includeEdited)
		if err != nil {
			res.KeptUnreadable++
			kept[row.ID] = true
			e.log().Warn("undo: activity not re-read, kept", "activity", row.ID, "error", safeError(err))
			continue
		}
		if check.Outcome == wfwrite.Gone {
			continue
		}
		if check.Kept != "" {
			res.count(check.Kept)
			kept[row.ID] = true
			continue
		}
		targets = append(targets, row.ID)
		if d := wf.LocalDay(row.Date, e.Location); d != "" {
			if res.From == "" || d < res.From {
				res.From = d
			}
			if d > res.To {
				res.To = d
			}
		}
	}
	res.Delete = len(targets)
	if !apply {
		return res, nil
	}
	openingDeleted := false
	for _, id := range targets {
		// Re-read and checked again right before its delete.
		del, err := e.W.DeleteForUndo(ctx, id, includeEdited)
		if err == nil && del.Outcome == wfwrite.Failed {
			err = del.Err
		}
		if err != nil {
			return res, fmt.Errorf("delete activity %s (%d of %d deleted; run undo again): %w", id, res.Deleted, len(targets), err)
		}
		switch {
		case del.Kept != "":
			res.count(del.Kept)
			kept[id] = true
			continue
		case del.Outcome == wfwrite.Written:
			res.Deleted++
		}
		if m.OpeningWfActivityID != nil && *m.OpeningWfActivityID == id {
			openingDeleted = true
		}
	}
	// Forget every ledger entry except those of the kept activities, so they
	// are recognised (not duplicated) when the account is imported again.
	now := ts(e.now())
	err = e.Store.Tx(ctx, func(tq *db.Queries) error {
		for _, en := range entries {
			if en.WfActivityID != nil && kept[*en.WfActivityID] {
				continue
			}
			if err := tq.DeleteLedgerEntry(ctx, en.ID); err != nil { // aliases cascade
				return err
			}
		}
		id := bankAccountID
		if err := tq.AcknowledgeAccountIssues(ctx, db.AcknowledgeAccountIssuesParams{AcknowledgedAt: &now, BankAccountID: &id}); err != nil {
			return err
		}
		if len(kept) == 0 {
			if err := tq.SetLedgerAccount(ctx, db.SetLedgerAccountParams{LedgerWfAccountID: nil, ID: bankAccountID}); err != nil {
				return err
			}
		}
		if openingDeleted {
			if err := tq.ClearOpening(ctx, bankAccountID); err != nil {
				return err
			}
		}
		return tq.ResetMappingProgress(ctx, db.ResetMappingProgressParams{UpdatedAt: now, BankAccountID: bankAccountID})
	})
	return res, err
}

// MergeBankAccount attaches a bank account that reappeared under a new
// identity (newID, without imported history: typically after re-authorising)
// to the known account oldID. Its connections move to oldID, its identity is
// remembered as an alias so later connections land on oldID directly, and
// the newID row (with its mapping, if any) is deleted. Record IDs keep using
// oldID's identity, so nothing is imported twice (§5.1).
func (e *Engine) MergeBankAccount(ctx context.Context, newID, oldID int64) error {
	ctx, release, err := e.acquireLease(ctx)
	if err != nil {
		return err
	}
	defer release()
	q := e.Store.Q
	if newID == oldID {
		return errors.New("choose another bank account")
	}
	nu, err := q.GetBankAccount(ctx, newID)
	if err != nil {
		return fmt.Errorf("bank account %d not found: %w", newID, err)
	}
	old, err := q.GetBankAccount(ctx, oldID)
	if err != nil {
		return fmt.Errorf("bank account %d not found: %w", oldID, err)
	}
	if !strings.EqualFold(nu.Currency, old.Currency) {
		return fmt.Errorf("the accounts have different currencies (%s, %s)", nu.Currency, old.Currency)
	}
	if n, err := q.CountLedgerEntries(ctx, newID); err != nil {
		return err
	} else if n > 0 {
		return errors.New("this bank account already has imported history of its own; undo or forget it first")
	}
	srcs, err := q.ListSourcesOfAccount(ctx, newID)
	if err != nil {
		return err
	}
	// One connection lists each account once: two accounts seen by the same
	// session are different accounts, never the same one under two identities.
	oldSrcs, err := q.ListSourcesOfAccount(ctx, oldID)
	if err != nil {
		return err
	}
	for _, a := range srcs {
		for _, b := range oldSrcs {
			if a.SessionID == b.SessionID {
				return errors.New("both accounts are listed by the same bank connection, so they are different accounts")
			}
		}
	}
	return e.Store.Tx(ctx, func(tq *db.Queries) error {
		for _, s := range srcs {
			if err := tq.UpsertBankAccountSource(ctx, db.UpsertBankAccountSourceParams{BankAccountID: oldID, SessionID: s.SessionID,
				AccountUid: s.AccountUid, PsuStatus: s.PsuStatus}); err != nil {
				return err
			}
		}
		if err := tq.InsertBankAccountAlias(ctx, db.InsertBankAccountAliasParams{IdentificationHash: nu.IdentificationHash,
			Currency: nu.Currency, BankAccountID: oldID}); err != nil {
			return err
		}
		return tq.DeleteBankAccount(ctx, newID) // sources and mapping cascade
	})
}
