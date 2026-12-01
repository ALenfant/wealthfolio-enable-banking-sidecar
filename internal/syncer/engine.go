// Package syncer runs sync passes from Enable Banking into Wealthfolio
// (DESIGN.md §15). Milestone 1 implements booked transactions; the pending
// lifecycle and reconciliation build on the same structure.
package syncer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfwrite"
)

// Ledger states (schema v1).
const (
	StateWritten       = "written"
	StateConfirmed     = "confirmed"
	StateSkippedByUser = "skipped_by_user"
	StateDeletedInWF   = "deleted_in_wf"
	StateVoided        = "voided"
	StateInvalid       = "invalid"
	StateConflict      = "conflict"
	StateWriteFailed   = "write_failed"
)

func unresolved(state string) bool {
	return state == StateInvalid || state == StateConflict || state == StateWriteFailed
}

// Account statuses in a run report.
const (
	StatusOK      = "ok"
	StatusPartial = "partial"
	StatusError   = "error"
	StatusSkipped = "skipped"
)

const (
	horizonDays  = 89 // banks commonly serve 90 days after the first hour
	longestAfter = 90 // use strategy=longest when the start date is older than this
	leaseTTL     = 30 * time.Minute
)

// Back-off after bank-side refusals (Enable Banking FAQ): wait 6 h after a
// rate limit; retry bank errors after 1 min, 1 h, 2 h, then every 4 h.
const rateLimitBackoff = 6 * time.Hour

var bankErrorBackoff = []time.Duration{time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour}

func (e *Engine) setBackoff(ctx context.Context, bankAccountID int64, until time.Time, reason string) {
	if err := e.Store.Q.UpsertBackoff(ctx, db.UpsertBackoffParams{BankAccountID: bankAccountID, Until: ts(until), Reason: reason}); err != nil {
		e.log().Warn("record back-off", "error", err)
	}
}

// Weekly deep re-read (DESIGN.md §6.1): banks sometimes add transactions
// weeks after their booking date, outside the incremental window.
const (
	deepReadEvery       = 7 * 24 * time.Hour
	deepReadRetryWindow = 20 * time.Hour // after an attempt the budget could not cover
)

// deepReadDue reports whether this run should re-read the full window. An
// unattended run retries at most once per retry window, so a deep read that
// does not fit the budget never blocks normal syncs.
func deepReadDue(m db.Mapping, now time.Time, attended bool) bool {
	if m.DeepReadAt != nil {
		if last, err := time.Parse(time.RFC3339, *m.DeepReadAt); err == nil && now.Sub(last) < deepReadEvery {
			return false
		}
	}
	if attended || m.DeepReadAttemptAt == nil {
		return true
	}
	last, err := time.Parse(time.RFC3339, *m.DeepReadAttemptAt)
	return err != nil || now.Sub(last) >= deepReadRetryWindow
}

// Engine runs syncs.
type Engine struct {
	Store    *store.Store
	WF       *wf.Client
	W        *wfwrite.Writer // the only way to change Wealthfolio
	EB       *eb.Registry
	Location *time.Location // for "today" and the day of Wealthfolio dates
	Tuning                  // initial settings; SetTuning replaces them
	Log      *slog.Logger
	Now      func() time.Time

	override        atomic.Pointer[Tuning]
	leaseRenewEvery time.Duration // tests; 0 = leaseTTL/6
}

// Tuning holds the sync settings that can change while the sidecar runs.
type Tuning struct {
	OverscanDays      int             // days re-read before the checkpoint
	MatchWindowDays   int             // pending ↔ booked pairing window (days)
	VanishAfterDays   int             // pending rows not seen for this long are voided
	Tolerance         decimal.Decimal // reconciliation tolerance
	PSUExcludedASPSPs []string        // banks that reject PSU headers: always fetched unattended

	TransfersLink      bool     // convert pairs of own-account transfers (DESIGN.md §7.4)
	TransferKeywords   []string // words that mark a description as a transfer
	TransferWindowDays int      // most days between a transfer's two sides
	TransfersSince     string   // RFC 3339: entries first seen earlier are never converted
}

// SetTuning replaces the sync settings; it is safe while a sync runs.
func (e *Engine) SetTuning(t Tuning) { e.override.Store(&t) }

// TuningNow returns the current sync settings.
func (e *Engine) TuningNow() Tuning {
	if t := e.override.Load(); t != nil {
		return *t
	}
	return e.Tuning
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

func (e *Engine) log() *slog.Logger {
	if e.Log != nil {
		return e.Log
	}
	return slog.Default()
}

func (e *Engine) today() time.Time {
	loc := e.Location
	if loc == nil {
		loc = time.UTC
	}
	y, m, d := e.now().In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// prefetchMaxAge bounds how old a preview's fetch may be when imported.
const prefetchMaxAge = time.Hour

func firstNonEmptyStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// psuExcluded reports whether a bank is configured as rejecting PSU headers.
func (e *Engine) psuExcluded(aspsp string) bool {
	for _, name := range e.TuningNow().PSUExcludedASPSPs {
		if strings.EqualFold(strings.TrimSpace(name), aspsp) {
			return true
		}
	}
	return false
}

func day(t time.Time) string               { return t.Format(time.DateOnly) }
func parseDay(s string) (time.Time, error) { return time.Parse(time.DateOnly, s) }

// Trigger describes who started a run.
type Trigger struct {
	Name string        // "schedule", "manual", "cli"
	PSU  eb.PSUHeaders // non-nil when a user is present (attended run)
	Only []int64       // restrict to these bank account ids (optional)
	// DryRun fetches and plans without writing to Wealthfolio or the ledger;
	// the result is in AccountReport.Preview.
	DryRun bool
	// SkipPreview allows a first import without a preview (explicit bypass).
	SkipPreview bool
	// Prefetched imports a preview's fetch instead of calling the bank again.
	Prefetched *Prefetch
	// Exclude lists records of the preview the user excluded; they are
	// recorded only once the preview is accepted for import.
	Exclude []normalize.Record
	// OpeningDeposit creates the opening balance after a first import when it
	// can be derived reliably from the bank balance (openingDeposit).
	OpeningDeposit bool
}

// Prefetch is the bank response a preview read, kept to import it unchanged.
type Prefetch struct {
	BankAccountID int64
	Txs           []eb.Transaction
	From, To      string
	FetchedAt     time.Time
	Clamped       bool // the bank only served a shorter window than the mapping asked for
	// Balances read right after the transactions, for the opening balance;
	// BalanceErr says why there are none.
	Balances   []eb.Balance
	BalanceErr string
	// The mapping the preview was built for: its overlaps were checked against
	// this Wealthfolio account, so the import must target the same one.
	WfAccountID   string
	Currency      string
	ImportPending int64
}

// Attended reports whether the run is user-present.
func (t Trigger) Attended() bool { return t.PSU != nil }

// Report is the outcome of a run.
type Report struct {
	RunID    int64  `json:"run_id"`
	Trigger  string `json:"trigger"`
	Status   string `json:"status"`
	Started  string `json:"started"`
	Finished string `json:"finished"`
	Error    string `json:"error,omitempty"`
	// WFVersion is the Wealthfolio version the run wrote to; WFUnverified
	// says it is not one the contract tests verified (versions.txt).
	WFVersion    string          `json:"wf_version,omitempty"`
	WFUnverified bool            `json:"wf_unverified,omitempty"`
	Accounts     []AccountReport `json:"accounts"`
	// Transfers is set when transfer linking is on (counts only).
	Transfers *TransferReport `json:"transfers,omitempty"`
}

// AccountReport is the outcome for one bank account. It holds counts only:
// no amounts, IBANs or counterparties (DESIGN.md §12.3).
type AccountReport struct {
	BankAccountID  int64          `json:"bank_account_id"`
	Status         string         `json:"status"`
	Reason         string         `json:"reason,omitempty"`
	Error          string         `json:"error,omitempty"`
	Window         [2]string      `json:"window"`
	Backfill       bool           `json:"backfill,omitempty"`
	DeepRead       bool           `json:"deep_read,omitempty"` // full-window re-read (late arrivals)
	Preview        *Preview       `json:"-"`                   // dry runs only; holds amounts, never stored
	Prefetch       *Prefetch      `json:"-"`                   // dry runs only: the fetch, to import it
	Pages          int            `json:"pages"`
	Fetched        int            `json:"fetched"`
	Skipped        map[string]int `json:"skipped,omitempty"`
	Created        int            `json:"created"`
	Confirmed      int            `json:"confirmed"`
	Unchanged      int            `json:"unchanged"`
	Rekeyed        int            `json:"rekeyed,omitempty"` // known rows the bank now lists under another id
	Redated        int            `json:"redated,omitempty"` // activities moved to the day the bank moved their row to
	Invalid        int            `json:"invalid"`
	Conflicts      int            `json:"conflicts"`
	WriteFailed    int            `json:"write_failed"`
	DeletedInWF    int            `json:"deleted_in_wf"`
	Promoted       int            `json:"promoted"`
	PendingUpd     int            `json:"pending_updated"`
	Voided         int            `json:"voided"`
	Superseded     int            `json:"superseded"`
	UserEdited     int            `json:"user_edited"`
	Reconcile      string         `json:"reconcile,omitempty"` // ok, gap, or why it was unavailable
	GapChanged     bool           `json:"gap_changed,omitempty"`
	Opening        *Opening       `json:"opening,omitempty"`         // opening balance created by this run
	OpeningSkipped string         `json:"opening_skipped,omitempty"` // why it was not created, when asked
	Checkpoint     string         `json:"checkpoint,omitempty"`
}

// ErrAlreadyRunning is returned when another run holds the lease.
var ErrAlreadyRunning = errors.New("a sync is already running")

// ErrLeaseLost is the cause of a lease context cancelled because another
// process took the run lease.
var ErrLeaseLost = errors.New("the run lease was lost")

// acquireLease takes the single run lease (sync runs, rebuilds, resolutions
// and undo are exclusive). The work must use the returned context: it is
// cancelled, with ErrLeaseLost as cause, as soon as a renewal finds the lease
// held by another process, so nothing is written without it. release must be
// called when done.
func (e *Engine) acquireLease(ctx context.Context) (context.Context, func(), error) {
	q := e.Store.Q
	holder := randomID()
	now := e.now()
	if err := q.EnsureRunLeaseRow(ctx); err != nil {
		return nil, nil, err
	}
	n, err := q.AcquireRunLease(ctx, db.AcquireRunLeaseParams{
		Holder: store.Str(holder), ExpiresAt: store.Str(ts(now.Add(leaseTTL))), Now: store.Str(ts(now)),
	})
	if err != nil {
		return nil, nil, err
	}
	if n == 0 {
		return nil, nil, ErrAlreadyRunning
	}
	leaseCtx, cancel := context.WithCancelCause(ctx)
	every := e.leaseRenewEvery
	if every <= 0 {
		every = leaseTTL / 6
	}
	// Renew the lease while the work runs, so a long run never loses it to
	// another process (the lease only expires if this process dies).
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				n, err := q.RenewRunLease(context.WithoutCancel(ctx), db.RenewRunLeaseParams{
					ExpiresAt: store.Str(ts(e.now().Add(leaseTTL))), Holder: store.Str(holder)})
				if err != nil || n == 0 {
					e.log().Error("run lease lost: stopping the work", "error", err)
					cancel(ErrLeaseLost)
					return
				}
			}
		}
	}()
	return leaseCtx, func() {
		close(stop)
		<-done
		cancel(context.Canceled)
		_ = q.ReleaseRunLease(context.WithoutCancel(ctx), store.Str(holder))
	}, nil
}

// WithLease runs fn while holding the run lease, so it never overlaps a sync,
// a rebuild or an issue resolution. fn gets the lease's context. It returns
// ErrAlreadyRunning if busy.
func (e *Engine) WithLease(ctx context.Context, fn func(ctx context.Context) error) error {
	ctx, release, err := e.acquireLease(ctx)
	if err != nil {
		return err
	}
	defer release()
	return fn(ctx)
}

// Run syncs every enabled mapping (or Trigger.Only), grouped by Wealthfolio profile.
func (e *Engine) Run(ctx context.Context, trig Trigger) (*Report, error) {
	q := e.Store.Q
	start := e.now()
	ctx, release, err := e.acquireLease(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	runID, err := q.InsertRun(ctx, db.InsertRunParams{Trigger: trig.Name, StartedAt: ts(start)})
	if err != nil {
		return nil, err
	}
	rep := &Report{RunID: runID, Trigger: trig.Name, Started: ts(start)}
	defer func() {
		rep.Finished = ts(e.now())
		b, _ := json.Marshal(rep)
		_ = q.FinishRun(context.WithoutCancel(ctx), db.FinishRunParams{
			FinishedAt: store.Str(rep.Finished), Status: store.Str(rep.Status), ReportJson: store.Str(string(b)), ID: runID,
		})
	}()

	if err := e.WF.Login(ctx); err != nil {
		rep.Status, rep.Error = StatusError, err.Error()
		return rep, err
	}
	wfVersion, err := e.WF.CheckVersion(ctx)
	if err != nil {
		rep.Status, rep.Error = StatusError, err.Error()
		return rep, err
	}
	rep.WFVersion = wfVersion
	if !wf.Verified(wfVersion) {
		rep.WFUnverified = true
		e.warnUnverified(ctx, wfVersion)
	}
	mappings, err := q.ListMappings(ctx) // ordered by profile (one profile grant per session)
	if err != nil {
		rep.Status, rep.Error = StatusError, err.Error()
		return rep, err
	}
	targets := targetCache{}
	only := map[int64]bool{}
	for _, id := range trig.Only {
		only[id] = true
	}
	for _, m := range mappings {
		if m.Enabled == 0 || (len(only) > 0 && !only[m.BankAccountID]) {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		ar := e.syncAccount(ctx, runID, m, trig, targets)
		rep.Accounts = append(rep.Accounts, ar)
		lvl := slog.LevelInfo
		if ar.Status == StatusError {
			lvl = slog.LevelWarn
		}
		e.log().Log(ctx, lvl, "account synced", "bank_account", ar.BankAccountID, "status", ar.Status,
			"reason", ar.Reason, "created", ar.Created, "confirmed", ar.Confirmed, "invalid", ar.Invalid,
			"conflicts", ar.Conflicts, "write_failed", ar.WriteFailed, "pages", ar.Pages, "error", ar.Error)
	}
	if !trig.DryRun && ctx.Err() == nil {
		rep.Transfers = e.linkTransfers(ctx, wfVersion)
	}
	rep.Status = overall(rep.Accounts)
	return rep, ctx.Err()
}

// PausedReasons are skip reasons that stop an account until the user acts
// (or reconnects): they make a run partial and /status unhealthy at once.
// Budget, back-off or a first import waiting for its preview are transient.
var PausedReasons = map[string]bool{
	"breaker": true, "vanish_guard": true, "mapping_invalid": true, "mapping_moved": true, "consent": true,
	IssueHistoryEmpty: true,
}

func overall(accts []AccountReport) string {
	status := StatusOK
	for _, a := range accts {
		switch a.Status {
		case StatusSkipped:
			if PausedReasons[a.Reason] {
				status = StatusPartial
			}
		case StatusError:
			if status == StatusOK {
				status = StatusPartial
			}
		case StatusPartial:
			status = StatusPartial
		}
	}
	allErr := len(accts) > 0
	for _, a := range accts {
		if a.Status != StatusError {
			allErr = false
		}
	}
	if allErr {
		return StatusError
	}
	return status
}

func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// --- per account ---------------------------------------------------------------

func (e *Engine) syncAccount(ctx context.Context, runID int64, m db.Mapping, trig Trigger, targets targetCache) (ar AccountReport) {
	ar = AccountReport{BankAccountID: m.BankAccountID, Skipped: map[string]int{}}
	q := e.Store.Q
	now := e.now()
	fail := func(err error) AccountReport {
		ar.Status, ar.Error = StatusError, err.Error()
		return ar
	}

	acct, err := q.GetBankAccount(ctx, m.BankAccountID)
	if err != nil {
		return fail(err)
	}
	accountKey := normalize.AccountKey(acct.IdentificationHash, m.Currency)

	// A ledger belongs to one Wealthfolio account: syncing it into another
	// would mark its history deleted there and import nothing (§10.3, §20).
	entryCount, err := q.CountLedgerEntries(ctx, m.BankAccountID)
	if err != nil {
		return fail(err)
	}
	switch {
	case entryCount > 0 && acct.LedgerWfAccountID != nil && *acct.LedgerWfAccountID != m.WfAccountID:
		ar.Status, ar.Reason = StatusSkipped, "mapping_moved"
		ar.Error = "this bank account was imported into another Wealthfolio account"
		e.issueOnce(ctx, "mapping_invalid", m.BankAccountID, map[string]string{"reason": "This bank account was imported into " +
			"another Wealthfolio account. Map it back, or remove the mapping with \"forget imported history\" first."})
		return ar
	case acct.LedgerWfAccountID == nil || *acct.LedgerWfAccountID != m.WfAccountID:
		target := m.WfAccountID
		if err := q.SetLedgerAccount(ctx, db.SetLedgerAccountParams{LedgerWfAccountID: &target, ID: m.BankAccountID}); err != nil {
			return fail(err)
		}
	}

	// Source: healthiest authorised session.
	srcs, err := q.ListSourcesForAccount(ctx, m.BankAccountID)
	if err != nil {
		return fail(err)
	}
	var src *db.ListSourcesForAccountRow
	for i := range srcs {
		s := &srcs[i]
		if s.Status == eb.SessionAuthorized && s.ValidUntil > ts(now) && s.AccountUid != nil && *s.AccountUid != "" {
			src = s
			break
		}
	}
	if src == nil {
		ar.Status, ar.Reason = StatusSkipped, "consent"
		return ar
	}
	client, ok := e.EB.Get(src.AppID)
	if !ok {
		ar.Status, ar.Reason = StatusSkipped, "consent"
		ar.Error = "the Enable Banking application of this connection is no longer configured"
		return ar
	}

	// The mapped Wealthfolio account must still be a valid target: an archived
	// or deleted account hides its activities from search, which would
	// otherwise look like the user deleted them all (DESIGN.md §10.3, §20).
	e.WF.UseProfile(deref(m.WfProfileID))
	if reason, err := e.checkTarget(ctx, m, targets); err != nil {
		return fail(fmt.Errorf("read Wealthfolio accounts: %w", err))
	} else if reason != "" {
		ar.Status, ar.Reason, ar.Error = StatusSkipped, "mapping_invalid", reason
		e.issueOnce(ctx, "mapping_invalid", m.BankAccountID, map[string]string{"reason": reason})
		return ar
	}

	// Window (DESIGN.md §6.1).
	today := e.today()
	startDate, err := parseDay(m.StartDate)
	if err != nil {
		return fail(fmt.Errorf("mapping start date: %w", err))
	}
	backfill := m.BackfillDoneAt == nil
	if backfill && !trig.Attended() && trig.Name == "schedule" {
		ar.Status, ar.Reason = StatusSkipped, "backfill"
		return ar
	}
	query := eb.TransactionsQuery{TransactionStatus: eb.StatusBooked, Strategy: "default", DateTo: day(today)}
	if m.ImportPending == 1 {
		query.TransactionStatus = "" // booked and pending in one call
	}
	// Banks listed as rejecting PSU headers are always fetched unattended.
	attended := trig.Attended() && !e.psuExcluded(src.AspspName)
	from := startDate
	deep := false
	if backfill {
		if today.Sub(startDate) > longestAfter*24*time.Hour {
			query.Strategy = "longest"
		}
	} else {
		horizon := today.AddDate(0, 0, -horizonDays)
		from = maxTime(startDate, horizon)
		deep = deepReadDue(m, now, attended)
		if m.CheckpointDate != nil {
			// After a long interruption (consent lapse, outage, an unresolved
			// record pinning the checkpoint), part of the gap is beyond what
			// the bank serves: say so instead of skipping it silently (§6.1.1).
			if cp, err := parseDay(*m.CheckpointDate); err == nil && cp.AddDate(0, 0, 1).Before(horizon) && !trig.DryRun {
				e.issueOnce(ctx, "gap_possible", m.BankAccountID, map[string]string{"reason": fmt.Sprintf(
					"The last complete sync covered up to %s, but the bank only serves transactions from %s. Transactions "+
						"from %s to %s could not be read: check the bank statement and enter missing ones in Wealthfolio. "+
						"If an unresolved issue held the sync back, resolve it.",
					day(cp), day(horizon), day(cp.AddDate(0, 0, 1)), day(horizon.AddDate(0, 0, -1)))})
			}
		}
		if m.CheckpointDate != nil && !deep {
			if cp, err := parseDay(*m.CheckpointDate); err == nil {
				from = maxTime(maxTime(startDate, horizon), cp.AddDate(0, 0, -e.TuningNow().OverscanDays))
			}
		}
		// Keep every open pending row inside the window (void rule, §9.3).
		if oldest, err := q.OldestOpenPendingDate(ctx, m.BankAccountID); err == nil && oldest != nil {
			if d, err := parseDay(fmt.Sprint(oldest)); err == nil && d.Before(from) {
				from = maxTime(maxTime(startDate, horizon), d)
			}
		}
	}
	if from.After(today) {
		from = today
	}
	query.DateFrom = day(from)
	ar.Window = [2]string{query.DateFrom, query.DateTo}
	ar.Backfill = backfill
	ar.DeepRead = deep

	// First import: a preview is required, and its fetch is imported as is so
	// the bank is not called twice (DESIGN.md §10.2). A preview the bank
	// limited to its 90-day horizon starts later than the mapping.
	pf := trig.Prefetched
	if pf != nil {
		sameWindow := pf.From == query.DateFrom || (pf.Clamped && pf.From > query.DateFrom)
		sameMapping := pf.WfAccountID == m.WfAccountID && pf.Currency == m.Currency && pf.ImportPending == m.ImportPending
		if pf.BankAccountID != m.BankAccountID || !backfill || !sameWindow || !sameMapping || now.Sub(pf.FetchedAt) > prefetchMaxAge {
			return fail(errors.New("the preview no longer matches this account (mapping changed, already imported, or too old); run the preview again"))
		}
		query.DateFrom, query.DateTo = pf.From, pf.To
		ar.Window = [2]string{pf.From, pf.To}
		// The user's exclusions from that preview, now that it is accepted.
		if _, err := e.skipRecords(ctx, m.BankAccountID, trig.Exclude); err != nil {
			return fail(fmt.Errorf("record exclusions: %w", err))
		}
	} else if backfill && !trig.DryRun && !trig.SkipPreview {
		ar.Status, ar.Reason = StatusSkipped, "preview_required"
		ar.Error = "the first import of an account needs a preview, or an explicit import without preview"
		return ar
	}

	// Rate budget (DESIGN.md §6.4).
	if !attended && pf == nil { // a user-present run ignores back-offs (DESIGN.md §5.6)
		if bo, err := q.GetBackoff(ctx, m.BankAccountID); err == nil && bo.Until > ts(now) {
			ar.Status, ar.Reason = StatusSkipped, "backoff"
			ar.Error = fmt.Sprintf("waiting until %s after %s", bo.Until, bo.Reason)
			return ar
		}
	}
	var psu eb.PSUHeaders
	if attended {
		psu = trig.PSU
	}
	beforePage := func(page int) error {
		return q.InsertAPICall(ctx, db.InsertAPICallParams{
			BankAccountID: m.BankAccountID, At: ts(e.now()), Kind: "transactions", Attended: boolInt(attended),
		})
	}

	// What earlier syncs already read, for the duplicate breaker (before this
	// fetch is recorded).
	prevCover, err := q.LastCompleteCoverage(ctx, m.BankAccountID)
	if err != nil {
		return fail(err)
	}
	var (
		txs   []eb.Transaction
		pages int
		ferr  error
	)
	clamped := pf != nil && pf.Clamped
	if pf != nil {
		txs = pf.Txs
	} else {
		txs, pages, ferr = client.Transactions(ctx, *src.AccountUid, query, psu, beforePage)
		// A bank that rejects PSU headers: retry once without them, which
		// makes this an unattended fetch (budget applies) (DESIGN.md §6.4).
		if ferr != nil && errors.Is(ferr, eb.ErrPSUHeaders) && psu != nil {
			e.issueOnce(ctx, "psu_rejected", m.BankAccountID, map[string]string{"reason": fmt.Sprintf(
				"%s rejected the user-presence (PSU) headers, so this sync ran as a background one, under the "+
					"bank's daily limit. Add %q to enable_banking.psu_header_excluded_aspsps to skip the attempt.", src.AspspName, src.AspspName)})
			attended, psu = false, nil
			var more int
			txs, more, ferr = client.Transactions(ctx, *src.AccountUid, query, nil, beforePage)
			pages += more
		}
		// A start date beyond what the bank serves: read what it allows (its
		// usual 90-day horizon) and say so (DESIGN.md §6.1).
		if horizon := day(today.AddDate(0, 0, -horizonDays)); ferr != nil && errors.Is(ferr, eb.ErrWrongPeriod) && query.DateFrom < horizon {
			e.issueOnce(ctx, "history_short", m.BankAccountID, map[string]string{"reason": fmt.Sprintf(
				"The bank refused to return transactions from %s and only serves them from %s. Older transactions were not "+
					"imported; enter them in Wealthfolio yourself, or reconnect the bank and import within the first hour "+
					"(some banks give full history only then).", query.DateFrom, horizon)})
			query.DateFrom, query.Strategy = horizon, "default"
			ar.Window[0], clamped = horizon, true
			var more int
			txs, more, ferr = client.Transactions(ctx, *src.AccountUid, query, psu, beforePage)
			pages += more
		}
	}
	ar.Pages = pages
	coverage := db.InsertFetchCoverageParams{
		BankAccountID: m.BankAccountID, RunID: runID, DateFrom: query.DateFrom, DateTo: query.DateTo,
		Complete: boolInt(ferr == nil), Pages: int64(pages), Attended: boolInt(attended),
	}
	if ferr != nil {
		coverage.Error = store.Str(ferr.Error())
	}
	// A preview's fetch is not "already read": nothing from it was imported.
	if !trig.DryRun {
		if _, err := q.InsertFetchCoverage(ctx, coverage); err != nil {
			return fail(err)
		}
	}
	if ferr != nil {
		if deep && !trig.DryRun { // retry the deep read tomorrow; normal windows meanwhile
			_ = q.SetDeepRead(ctx, db.SetDeepReadParams{DeepReadAt: m.DeepReadAt, DeepReadAttemptAt: store.Str(ts(now)), BankAccountID: m.BankAccountID})
		}
		switch {
		case errors.Is(ferr, eb.ErrRateLimited):
			e.setBackoff(ctx, m.BankAccountID, now.Add(rateLimitBackoff), "rate_limited")
			ar.Status, ar.Reason, ar.Error = StatusSkipped, "rate_limited", ferr.Error()
		case errors.Is(ferr, eb.ErrASPSP):
			attempt := 1
			if bo, err := q.GetBackoff(ctx, m.BankAccountID); err == nil {
				if n, ok := strings.CutPrefix(bo.Reason, "bank_error:"); ok {
					if v, err := strconv.Atoi(n); err == nil {
						attempt = v + 1
					}
				}
			}
			delay := bankErrorBackoff[min(attempt, len(bankErrorBackoff))-1]
			e.setBackoff(ctx, m.BankAccountID, now.Add(delay), fmt.Sprintf("bank_error:%d", attempt))
			ar.Status, ar.Error = StatusError, ferr.Error()
		case errors.Is(ferr, eb.ErrSessionInvalid):
			_ = q.SetSessionStatus(ctx, db.SetSessionStatusParams{Status: eb.SessionExpired,
				LastCheckedAt: store.Str(ts(now)), LastError: store.Str(ferr.Error()), SessionID: src.SessionID})
			ar.Status, ar.Reason, ar.Error = StatusSkipped, "consent", ferr.Error()
		default:
			ar.Status, ar.Error = StatusError, ferr.Error()
		}
		return ar
	}

	// Normalise.
	normOpts := normalize.Options{AccountKey: accountKey, IncludePending: m.ImportPending == 1}
	if strings.EqualFold(acct.Currency, "XXX") {
		normOpts.Currency = m.Currency
	}
	recs, skipped := normalize.Normalize(txs, normOpts)
	ar.Fetched = len(txs)
	for _, s := range skipped {
		ar.Skipped[s.Reason]++
	}
	if !trig.DryRun {
		// Rows that could not be read: they may be real money movements.
		// Cancelled, rejected or held statuses are expected and stay silent.
		var parts []string
		total := 0
		for _, k := range []struct{ reason, label string }{
			{normalize.SkipBadAmount, "an unreadable amount"},
			{normalize.SkipNoDate, "no date"},
			{normalize.SkipOtherCurrency, "another currency than the mapped one"},
		} {
			if n := ar.Skipped[k.reason]; n > 0 {
				total += n
				parts = append(parts, fmt.Sprintf("%d with %s", n, k.label))
			}
		}
		if total > 0 {
			e.issueOnce(ctx, "skipped_rows", m.BankAccountID, map[string]string{"reason": fmt.Sprintf(
				"The bank sent %d transaction(s) that could not be imported (%s). Check the bank statement and enter them "+
					"in Wealthfolio yourself if needed; for other currencies, map that currency to its own Wealthfolio account.",
				total, strings.Join(parts, ", "))})
		}
	}
	if n := ar.Skipped[normalize.SkipNoDirection]; n > 0 && !trig.DryRun {
		e.issueOnce(ctx, "no_direction", m.BankAccountID, map[string]string{"reason": fmt.Sprintf(
			"The bank sent %d transaction(s) without saying whether money came in or went out, with a positive amount. "+
				"They were not imported (guessing could turn a payment into a deposit). Check the bank statement and enter "+
				"them in Wealthfolio yourself.", n)})
	}
	// longest ignores date_to and may return older rows: keep the window.
	var inWindow []normalize.Record
	for _, r := range recs {
		if r.Date < query.DateFrom {
			ar.Skipped["outside_window"]++
			continue
		}
		inWindow = append(inWindow, r)
	}

	// Select the Wealthfolio profile and read the account's activities in the
	// window, to detect rows the user deleted (DESIGN.md §10.3).
	e.WF.UseProfile(deref(m.WfProfileID))
	entries, err := q.ListLedgerEntries(ctx, m.BankAccountID)
	if err != nil {
		return fail(err)
	}
	if err := e.detectDeleted(ctx, m, entries, &ar); err != nil {
		var ve *vanishError
		if errors.As(err, &ve) {
			ar.Status, ar.Reason, ar.Error = StatusSkipped, "vanish_guard", ve.Error()
			e.issueOnce(ctx, "vanish_guard", m.BankAccountID, map[string]string{"reason": fmt.Sprintf(
				"%d of the %d activities imported for this account are no longer in Wealthfolio. Syncing is paused so they are not "+
					"forgotten by mistake (an archived or replaced account looks the same). If you deleted them on purpose, confirm below.",
				ve.vanished, ve.tracked)})
			return ar
		}
		return fail(fmt.Errorf("read Wealthfolio activities: %w", err))
	}
	entries, err = q.ListLedgerEntries(ctx, m.BankAccountID)
	if err != nil {
		return fail(err)
	}
	// A first import asked for more history than the bank returned (banks
	// often serve only 90 days after the first hour of a consent).
	emptyBackfill := false
	if backfill && !trig.DryRun && !clamped {
		horizon := today.AddDate(0, 0, -horizonDays)
		if startDate.Before(horizon) && len(txs) == 0 {
			// Some banks (BBVA) answer a date_from older than they keep with an
			// empty list instead of an error. Marking the import done would skip
			// that history for good, so it stays pending until the user says the
			// account really has no transactions (DESIGN.md §6.4).
			emptyBackfill = true
			e.issueOnce(ctx, IssueHistoryEmpty, m.BankAccountID, map[string]string{"reason": fmt.Sprintf(
				"The first import asked for transactions from %s and the bank returned none at all. Some banks answer this "+
					"way when they no longer serve that much history. The import is not marked done: scheduled syncs skip "+
					"this account until you run Sync now again (for example right after reconnecting the bank), or confirm "+
					"below that the account really has no transactions.", m.StartDate)})
		} else if startDate.Before(horizon) {
			earliest := ""
			for _, r := range recs {
				if earliest == "" || r.Date < earliest {
					earliest = r.Date
				}
			}
			if earliest == "" || earliest >= day(horizon.AddDate(0, 0, -7)) {
				e.issueOnce(ctx, "history_short", m.BankAccountID, map[string]string{"reason": fmt.Sprintf(
					"The import asked for transactions from %s, but the bank returned none before %s. It probably only serves "+
						"90 days now (many banks give full history only in the first hour after you authorise). Enter older "+
						"transactions in Wealthfolio, or reconnect the bank and import right away.", m.StartDate, firstNonEmptyStr(earliest, day(today)))})
			}
		}
	}

	// Plan and execute (DESIGN.md §9, §15).
	uniq := inWindow[:0:0]
	seenIDs := map[string]bool{}
	for _, r := range inWindow {
		if seenIDs[r.ID] {
			ar.Skipped["duplicate_id"]++ // cannot happen with suffixed IDs; never drop silently
			continue
		}
		seenIDs[r.ID] = true
		uniq = append(uniq, r)
	}
	aliasRows, err := q.ListAliases(ctx, m.BankAccountID)
	if err != nil {
		return fail(err)
	}
	aliases := map[string]int64{}
	for _, a := range aliasRows {
		aliases[a.RecordID] = a.LedgerEntryID
	}
	plan := BuildPlan(PlanInput{
		Records: uniq, Entries: entries, Aliases: aliases, Complete: true,
		CoverFrom: query.DateFrom, CoverTo: query.DateTo, ImportPending: m.ImportPending == 1,
		MatchWindowDays: e.TuningNow().MatchWindowDays, VanishAfterDays: e.TuningNow().VanishAfterDays, Now: now,
	})
	ar.Unchanged += plan.Unchanged
	ar.Superseded += plan.Superseded
	if trig.DryRun {
		pv, err := e.buildPreview(ctx, m, plan, query.DateFrom, query.DateTo)
		if err != nil {
			return fail(fmt.Errorf("preview: %w", err))
		}
		ar.Preview, ar.Status = pv, StatusOK
		ar.Prefetch = &Prefetch{BankAccountID: m.BankAccountID, Txs: txs, From: query.DateFrom, To: query.DateTo, FetchedAt: now,
			Clamped: clamped, WfAccountID: m.WfAccountID, Currency: m.Currency, ImportPending: m.ImportPending}
		if backfill && m.WfAccountType == wf.AccountTypeCash {
			_ = q.InsertAPICall(ctx, db.InsertAPICallParams{BankAccountID: m.BankAccountID, At: ts(now), Kind: "balances", Attended: boolInt(attended)})
			if bals, err := client.Balances(ctx, *src.AccountUid, psu); err != nil {
				ar.Prefetch.BalanceErr = err.Error()
				if errors.Is(err, eb.ErrRateLimited) {
					e.setBackoff(ctx, m.BankAccountID, now.Add(rateLimitBackoff), "rate_limited")
				}
			} else {
				ar.Prefetch.Balances = bals
			}
		}
		if backfill {
			e.openingOffer(ctx, m, accountKey, ar.Prefetch, ar.Skipped, pv)
		}
		return ar
	}
	if !backfill {
		if suspect, base, from, to := breakerCounts(plan, uniq, prevCover); suspect >= breakerMin && suspect*100 >= breakerPct*base {
			if m.OverrideBreaker == 0 {
				ar.Status, ar.Reason = StatusSkipped, "breaker"
				ar.Error = fmt.Sprintf("%d new transactions dated in an already imported period; nothing imported", suspect)
				e.issueOnce(ctx, IssueBreaker, m.BankAccountID, map[string]string{"reason": fmt.Sprintf(
					"The bank returned %d transactions dated between %s and %s that were not imported before, out of %d for that "+
						"period, which was already imported. This usually means the bank changed its transaction ids, and importing "+
						"them would duplicate activities. Nothing was imported for this account. Check the bank's statement: if "+
						"these transactions are genuine, choose Import anyway.", suspect, from, to, base)})
				return ar
			}
		}
	}
	x := &executor{e: e, m: m, accountKey: accountKey, ar: &ar, aliases: aliases, now: now}
	if err := x.run(ctx, plan); err != nil {
		return fail(err)
	}
	// Open pending rows the bank can no longer be asked about (older than its
	// horizon) are never voided automatically: the user decides (§9.3).
	if stale, err := q.ListLedgerEntries(ctx, m.BankAccountID); err == nil {
		horizon := day(today.AddDate(0, 0, -horizonDays))
		for _, en := range stale {
			if !open(&en) || en.KeptAt != nil || en.TxDate >= horizon {
				continue
			}
			id := en.ID
			if exists, err := q.OpenIssueExistsForEntry(ctx, db.OpenIssueExistsForEntryParams{Kind: "pending_stale", LedgerEntryID: &id}); err == nil && !exists {
				e.issue(ctx, "pending_stale", m.BankAccountID, &id, map[string]string{"record": en.RecordID, "reason": fmt.Sprintf(
					"This transaction (%s) is still pending in Wealthfolio, but it is older than the 90 days the bank can be asked "+
						"about, so the sidecar cannot tell whether it was booked or cancelled. Check the bank statement: void it, or keep it.",
					en.TxDate)})
			}
		}
	}
	if m.OverrideBreaker != 0 { // one-shot confirmation used
		_ = q.SetOverrideBreaker(ctx, db.SetOverrideBreakerParams{OverrideBreaker: 0, BankAccountID: m.BankAccountID})
	}

	// Checkpoint (DESIGN.md §6.1.1).
	unres, err := q.ListUnresolvedEntries(ctx, m.BankAccountID)
	if err != nil {
		return fail(err)
	}
	checkpoint := today
	for _, u := range unres {
		if d, err := parseDay(u.TxDate); err == nil && d.AddDate(0, 0, -1).Before(checkpoint) {
			checkpoint = d.AddDate(0, 0, -1)
		}
	}
	ar.Checkpoint = day(checkpoint)
	backfillDone := m.BackfillDoneAt
	if backfill && !emptyBackfill {
		backfillDone = store.Str(ts(now))
	}
	if backfill && !trig.DryRun {
		// Record what the bank gave, shown on the Accounts page.
		var earliest *string
		for _, r := range recs {
			if earliest == nil || r.Date < *earliest {
				earliest = store.Str(r.Date)
			}
		}
		if err := q.SetHistory(ctx, db.SetHistoryParams{HistoryRequestedFrom: store.Str(m.StartDate),
			HistoryEarliest: earliest, HistoryCheckedAt: store.Str(ts(now)), BankAccountID: m.BankAccountID}); err != nil {
			e.log().Warn("record history", "error", err)
		}
	}
	if err := q.SetMappingProgress(ctx, db.SetMappingProgressParams{
		CheckpointDate: store.Str(ar.Checkpoint), BackfillDoneAt: backfillDone, LastPagesNeeded: m.LastPagesNeeded,
		UpdatedAt: ts(now), BankAccountID: m.BankAccountID,
	}); err != nil {
		return fail(err)
	}

	if deep || backfill { // the full window was read completely
		_ = q.SetDeepRead(ctx, db.SetDeepReadParams{DeepReadAt: store.Str(ts(now)), DeepReadAttemptAt: store.Str(ts(now)), BankAccountID: m.BankAccountID})
	}
	_ = q.DeleteBackoff(ctx, m.BankAccountID)
	if refreshed, err := q.GetMapping(ctx, m.BankAccountID); err == nil {
		if trig.OpeningDeposit {
			ar.Opening, ar.OpeningSkipped = e.openingDeposit(ctx, refreshed, openingRequest{firstImport: backfill,
				excluded: len(trig.Exclude), accountKey: accountKey, prefetch: trig.Prefetched}, &ar)
		}
		e.reconcile(ctx, refreshed, client, *src.AccountUid, psu, &ar)
	}
	ar.Status = StatusOK
	if ar.WriteFailed > 0 || ar.Invalid > 0 || ar.Conflicts > 0 {
		ar.Status = StatusPartial
	}
	if emptyBackfill {
		// Not a success: the account waits for a retry or the user's confirmation.
		ar.Status, ar.Reason = StatusSkipped, IssueHistoryEmpty
		return ar
	}
	_ = q.SetLastSuccess(ctx, db.SetLastSuccessParams{LastSuccessAt: store.Str(ts(now)), BankAccountID: m.BankAccountID})
	return ar
}

// buildActivity maps a record to a Wealthfolio activity, validating it against
// the mapped account (DESIGN.md §7.2, §8.2).
func buildActivity(m db.Mapping, accountKey string, r normalize.Record) (wf.NewActivity, error) {
	typ, err := activityType(m, r)
	if err != nil {
		return wf.NewActivity{}, err
	}
	srcID := normalize.SourceRecordID(accountKey, r.ID)
	notes := normalize.Notes(r)
	status := wf.StatusPosted
	if !r.Booked() {
		status = wf.StatusPending
	}
	return wf.NewActivity{
		AccountID: m.WfAccountID, ActivityType: typ, ActivityDate: r.Date, Amount: r.Amount.String(),
		Currency: r.Currency, Status: status, Notes: &notes, SourceSystem: "ENABLE_BANKING",
		SourceRecordID: srcID, IdempotencyKey: wf.SourceRecordKey(m.WfAccountID, srcID),
		Metadata: metadataJSON(accountKey, r, []string{r.ID}),
	}, nil
}

// metadataJSON is the activity metadata, as the JSON string Wealthfolio expects.
func metadataJSON(accountKey string, r normalize.Record, recordIDs []string) string {
	meta, _ := json.Marshal(map[string]any{"enableBanking": metadataMap(accountKey, r, recordIDs)})
	return string(meta)
}

// metadataMap is the sidecar's enableBanking metadata object for a record.
func metadataMap(accountKey string, r normalize.Record, recordIDs []string) map[string]any {
	return map[string]any{
		"v": 1, "bankAccount": normalize.ShortAccount(accountKey), "recordId": r.ID, "recordIds": recordIDs,
		"fingerprint": r.Fingerprint, "bankTxCode": r.BankTxCode, "mcc": r.MCC,
		"direction": r.Direction, "counterparty": r.CounterpartyNorm,
	}
}

// activityType validates a record against the mapped account and returns the
// Wealthfolio activity type (DESIGN.md §7.2).
func activityType(m db.Mapping, r normalize.Record) (string, error) {
	if r.Currency != m.Currency {
		return "", fmt.Errorf("currency %s does not match the Wealthfolio account (%s)", r.Currency, m.Currency)
	}
	if r.Amount.Sign() <= 0 {
		return "", errors.New("zero amount")
	}
	var typ string
	switch {
	case m.WfAccountType == wf.AccountTypeCash && r.Direction == normalize.Credit:
		typ = wf.TypeDeposit
	case m.WfAccountType == wf.AccountTypeCash && r.Direction == normalize.Debit:
		typ = wf.TypeWithdrawal
	case m.WfAccountType == wf.AccountTypeCreditCard && r.Direction == normalize.Credit:
		typ = wf.TypeCredit
	case m.WfAccountType == wf.AccountTypeCreditCard && r.Direction == normalize.Debit:
		typ = wf.TypeWithdrawal
	default:
		return "", fmt.Errorf("unsupported account type %s", m.WfAccountType)
	}
	return typ, nil
}

// Duplicate breaker (DESIGN.md §15, §20): a run stops before writing when at
// least breakerMin new records, and breakerPct % of the records of that
// period, are dated in a period earlier syncs already read completely. A bank
// that changes its transaction ids looks exactly like that.
const (
	breakerMin   = 5
	breakerPct   = 20
	breakerGrace = 2 // days before the end of the read period: late bookings land there
)

// breakerCounts returns the planned creates dated in the already-read period,
// the number of fetched records in it, and the period itself.
func breakerCounts(p Plan, recs []normalize.Record, prev db.LastCompleteCoverageRow) (suspect, base int, from, to string) {
	if prev.DateFrom == "" || prev.DateTo == "" {
		return 0, 0, "", ""
	}
	end, err := parseDay(prev.DateTo)
	if err != nil {
		return 0, 0, "", ""
	}
	from, to = prev.DateFrom, day(end.AddDate(0, 0, -breakerGrace))
	in := func(d string) bool { return d >= from && d <= to }
	for _, a := range p.Actions {
		if a.Kind == ActCreate && a.Entry == nil && a.Rec != nil && in(a.Rec.Date) {
			suspect++
		}
	}
	for _, r := range recs {
		if in(r.Date) {
			base++
		}
	}
	return suspect, base, from, to
}

// Vanish guard (DESIGN.md §10.3): when Wealthfolio's search returns nothing,
// or at least vanishGuardMin activities and vanishGuardPct % of the tracked
// ones vanish at once, nothing is marked deleted until the user confirms.
const (
	vanishGuardMin = 5
	vanishGuardPct = 50
)

type vanishError struct{ vanished, tracked int }

func (v *vanishError) Error() string {
	return fmt.Sprintf("%d of %d imported activities vanished from Wealthfolio; waiting for confirmation", v.vanished, v.tracked)
}

// detectDeleted marks ledger entries whose Wealthfolio activity no longer
// exists, so they are never re-created (DESIGN.md §10.3).
func (e *Engine) detectDeleted(ctx context.Context, m db.Mapping, entries []db.LedgerEntry, ar *AccountReport) error {
	var tracked []db.LedgerEntry
	for _, en := range entries {
		// A changed row waiting for the user still has its activity: deleting
		// that activity settles it.
		if en.WfActivityID != nil && (en.State == StateWritten || en.State == StateConfirmed || en.State == StateVoided || en.State == StateConflict) {
			tracked = append(tracked, en)
		}
	}
	if len(tracked) == 0 {
		return nil
	}
	rows, err := e.WF.SearchAll(ctx, wf.SearchRequest{AccountIDFilter: []string{m.WfAccountID}})
	if err != nil {
		return err
	}
	present := map[string]bool{}
	for _, r := range rows {
		present[r.ID] = true
	}
	var vanished []db.LedgerEntry
	for _, en := range tracked {
		if !present[*en.WfActivityID] {
			vanished = append(vanished, en)
		}
	}
	if len(vanished) > 0 && m.OverrideVanish == 0 &&
		(len(rows) == 0 || (len(vanished) >= vanishGuardMin && len(vanished)*100 >= vanishGuardPct*len(tracked))) {
		return &vanishError{vanished: len(vanished), tracked: len(tracked)}
	}
	for _, en := range vanished {
		ar.DeletedInWF++
		if err := e.Store.Q.UpdateLedgerEntry(ctx, db.UpdateLedgerEntryParams{
			WfActivityID: en.WfActivityID, Status: en.Status, State: StateDeletedInWF, Fingerprint: en.Fingerprint,
			TxDate: en.TxDate, Amount: en.Amount, Direction: en.Direction, CounterpartyNorm: en.CounterpartyNorm, RecordJson: en.RecordJson, ID: en.ID,
		}); err != nil {
			return err
		}
		if en.State == StateConflict {
			if err := e.Store.Q.AcknowledgeIssuesForEntry(ctx, db.AcknowledgeIssuesForEntryParams{
				AcknowledgedAt: store.Str(ts(e.now())), LedgerEntryID: &en.ID}); err != nil {
				return err
			}
		}
	}
	if m.OverrideVanish != 0 { // one-shot confirmation used
		return e.Store.Q.SetOverrideVanish(ctx, db.SetOverrideVanishParams{OverrideVanish: 0, BankAccountID: m.BankAccountID})
	}
	return nil
}

// targetCache holds the Wealthfolio accounts of each profile for one run.
type targetCache map[string][]wf.Account

// checkTarget returns why the mapped Wealthfolio account can no longer receive
// activities ("" when it can). The profile must already be selected.
func (e *Engine) checkTarget(ctx context.Context, m db.Mapping, targets targetCache) (string, error) {
	profile := deref(m.WfProfileID)
	accts, ok := targets[profile]
	if !ok {
		var err error
		if accts, err = e.WF.Accounts(ctx, true); err != nil {
			return "", err
		}
		targets[profile] = accts
	}
	for _, a := range accts {
		if a.ID != m.WfAccountID {
			continue
		}
		switch {
		case a.IsArchived:
			return fmt.Sprintf("the Wealthfolio account %q is archived; unarchive it or change the mapping", a.Name), nil
		case !a.IsActive:
			return fmt.Sprintf("the Wealthfolio account %q is inactive; reactivate it or change the mapping", a.Name), nil
		case a.AccountType != m.WfAccountType:
			return fmt.Sprintf("the Wealthfolio account %q changed type to %s; save the mapping again", a.Name, a.AccountType), nil
		case a.TrackingMode == wf.TrackingHoldings:
			return fmt.Sprintf("the Wealthfolio account %q is now tracked by holdings, which ignores cash activities", a.Name), nil
		}
		return "", nil
	}
	return "the mapped Wealthfolio account no longer exists; map this bank account again", nil
}

// issueOnce records an account-level issue unless one of the same kind is open.
func (e *Engine) issueOnce(ctx context.Context, kind string, bankAccountID int64, detail map[string]string) {
	id := bankAccountID
	if open, err := e.Store.Q.OpenIssueExists(ctx, db.OpenIssueExistsParams{Kind: kind, BankAccountID: &id}); err == nil && open {
		return
	}
	e.issue(ctx, kind, bankAccountID, nil, detail)
}

func (e *Engine) issue(ctx context.Context, kind string, bankAccountID int64, entryID *int64, detail map[string]string) {
	b, _ := json.Marshal(detail)
	id := bankAccountID
	if _, err := e.Store.Q.InsertIssue(ctx, db.InsertIssueParams{
		Kind: kind, BankAccountID: &id, LedgerEntryID: entryID, DetailJson: store.Str(string(b)), CreatedAt: ts(e.now()),
	}); err != nil {
		e.log().Warn("record issue", "error", err)
	}
}

// IssueWFUnverified is raised once per Wealthfolio version the contract
// tests have not verified: syncing goes on, but the writer's assumptions
// about that version are unchecked.
const IssueWFUnverified = "wf_unverified"

func (e *Engine) warnUnverified(ctx context.Context, version string) {
	e.log().Warn("Wealthfolio version not verified with the sidecar; run make wf-check before relying on it", "version", version,
		"verified", strings.Join(wf.VerifiedVersions(), ", "))
	b, _ := json.Marshal(map[string]string{"version": version})
	detail := string(b)
	if seen, err := e.Store.Q.IssueWithDetailExists(ctx, db.IssueWithDetailExistsParams{Kind: IssueWFUnverified, DetailJson: &detail}); err != nil || seen {
		return
	}
	if _, err := e.Store.Q.InsertIssue(ctx, db.InsertIssueParams{Kind: IssueWFUnverified, DetailJson: &detail, CreatedAt: ts(e.now())}); err != nil {
		e.log().Warn("record issue", "error", err)
	}
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
