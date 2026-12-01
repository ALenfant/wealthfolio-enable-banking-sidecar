package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// RebuildResult summarises a ledger rebuild.
type RebuildResult struct {
	Found    int // activities of this bank account in Wealthfolio
	Added    int // ledger entries recreated
	Aliases  int
	Restored int // entries wrongly marked deleted_in_wf whose activity exists
}

// RebuildLedger recreates missing ledger entries of a mapped bank account from
// the Wealthfolio activities it wrote (DESIGN.md §8.4): Wealthfolio is the
// source of truth, the ledger a cache. Existing entries are left untouched.
// Each activity is adopted through the writer, so one it cannot prove
// untouched stays the user's.
func (e *Engine) RebuildLedger(ctx context.Context, bankAccountID int64) (*RebuildResult, error) {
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
	accountKey := normalize.AccountKey(acct.IdentificationHash, m.Currency)
	prefix := "eb:" + normalize.ShortAccount(accountKey) + ":"

	if err := e.WF.Login(ctx); err != nil {
		return nil, err
	}
	e.WF.UseProfile(deref(m.WfProfileID))
	rows, err := e.WF.SearchAll(ctx, wf.SearchRequest{AccountIDFilter: []string{m.WfAccountID}})
	if err != nil {
		return nil, err
	}
	existing, err := q.ListLedgerEntries(ctx, bankAccountID)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	byRecord := map[string]db.LedgerEntry{}
	for _, en := range existing {
		known[en.RecordID] = true
		byRecord[en.RecordID] = en
	}

	res := &RebuildResult{}
	now := ts(e.now())
	for _, row := range rows {
		if row.SourceSystem == nil || *row.SourceSystem != "ENABLE_BANKING" || row.SourceRecordID == nil {
			continue
		}
		recordID, ok := strings.CutPrefix(*row.SourceRecordID, prefix)
		if !ok {
			continue // another bank account mapped to the same Wealthfolio account
		}
		if recordID == OpeningRecordID {
			continue // not a bank transaction
		}
		res.Found++
		if known[recordID] {
			// An entry wrongly marked deleted (e.g. while the account was
			// archived) whose activity is still there is tracked again.
			if en, ok := byRecord[recordID]; ok && en.State == StateDeletedInWF {
				if _, err := e.W.Adopt(ctx, row.ID); err != nil {
					return res, err
				}
				if err := q.RestoreLedgerEntry(ctx, db.RestoreLedgerEntryParams{WfActivityID: store.Str(row.ID), ID: en.ID}); err != nil {
					return res, err
				}
				res.Restored++
			}
			continue
		}
		r, aliases, err := recordFromActivity(recordID, row, e.Location)
		if err != nil {
			e.log().Warn("rebuild: skipping activity", "activity", row.ID, "error", err)
			continue
		}
		state := StateWritten
		if row.Status == wf.StatusVoid {
			state = StateVoided
		}
		recJSON, _ := json.Marshal(r)
		if _, err := e.W.Adopt(ctx, row.ID); err != nil {
			return res, err
		}
		id, err := q.InsertLedgerEntry(ctx, db.InsertLedgerEntryParams{
			BankAccountID: bankAccountID, RecordID: recordID, WfActivityID: store.Str(row.ID),
			SourceRecordID: *row.SourceRecordID, Status: row.Status, State: state, Fingerprint: r.Fingerprint,
			TxDate: r.Date, Amount: r.Amount.String(), Direction: r.Direction, CounterpartyNorm: store.Str(r.CounterpartyNorm),
			FirstSeenAt: rebuiltFirstSeen(r.Date, now), LastSeenAt: now, RecordJson: string(recJSON),
		})
		if err != nil {
			return res, err
		}
		if linked(&row) {
			if err := q.MarkTransferLinked(ctx, db.MarkTransferLinkedParams{TransferLinkedAt: &now, ID: id}); err != nil {
				return res, err
			}
		}
		known[recordID] = true
		res.Added++
		for _, alias := range aliases {
			if alias == recordID {
				continue
			}
			if err := q.InsertLedgerAlias(ctx, db.InsertLedgerAliasParams{BankAccountID: bankAccountID, RecordID: alias, LedgerEntryID: id}); err != nil {
				return res, err
			}
			res.Aliases++
		}
	}
	return res, nil
}

// recordFromActivity reconstructs the ledger view of an activity from its
// fields and enableBanking metadata.
func recordFromActivity(recordID string, row wf.ActivityDetails, loc *time.Location) (normalize.Record, []string, error) {
	var r normalize.Record
	date := wf.LocalDay(row.Date, loc)
	if row.Amount == nil || date == "" {
		return r, nil, errors.New("missing amount or date")
	}
	amt, err := decimal.NewFromString(*row.Amount)
	if err != nil {
		return r, nil, err
	}
	meta, _ := row.Metadata["enableBanking"].(map[string]any)
	str := func(k string) string { v, _ := meta[k].(string); return v }

	r.ID, r.Amount, r.Currency, r.Date = recordID, amt.Abs(), row.Currency, date
	r.Rebuilt = true
	r.Status = "BOOK"
	if row.Status == wf.StatusPending {
		r.Status = "PDNG"
	}
	r.Direction = str("direction")
	if r.Direction == "" { // older metadata: infer from the type
		r.Direction = normalize.Credit
		if row.ActivityType == wf.TypeWithdrawal || row.ActivityType == wf.TypeTransferOut {
			r.Direction = normalize.Debit
		}
	}
	r.CounterpartyNorm = str("counterparty")
	r.Fingerprint = str("fingerprint")
	if r.Fingerprint == "" {
		return r, nil, errors.New("no fingerprint in metadata")
	}
	var aliases []string
	if ids, ok := meta["recordIds"].([]any); ok {
		for _, v := range ids {
			if s, ok := v.(string); ok {
				aliases = append(aliases, s)
			}
		}
	}
	return r, aliases, nil
}

// rebuiltFirstSeen is the first-seen time of a rebuilt entry: the real one is
// lost, so its transaction day stands in, which is never later.
func rebuiltFirstSeen(date, now string) string {
	if t := date + "T00:00:00Z"; date != "" && t < now {
		return t
	}
	return now
}
