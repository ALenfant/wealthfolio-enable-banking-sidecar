package syncer

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/shopspring/decimal"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// balancePreference: booked balances first (DESIGN.md §6.5).
var balancePreference = []string{"CLBD", "ITBD", "ITAV", "CLAV", "XPCD", "OPBD", "PRCD", "OTHR"}

// pickBalance returns the preferred balance in the given currency, signed.
func pickBalance(bals []eb.Balance, currency string) (eb.Balance, decimal.Decimal, bool) {
	rank := func(t string) int {
		for i, p := range balancePreference {
			if p == t {
				return i
			}
		}
		return len(balancePreference)
	}
	var best *eb.Balance
	for i := range bals {
		b := &bals[i]
		if !strings.EqualFold(b.BalanceAmount.Currency, currency) {
			continue
		}
		if best == nil || rank(b.BalanceType) < rank(best.BalanceType) {
			best = b
		}
	}
	if best == nil {
		return eb.Balance{}, decimal.Decimal{}, false
	}
	amt, err := decimal.NewFromString(strings.TrimSpace(best.BalanceAmount.Amount))
	if err != nil {
		return eb.Balance{}, decimal.Decimal{}, false
	}
	switch best.CreditDebitIndicator { // explicit indicator wins over the sign
	case "DBIT":
		amt = amt.Abs().Neg()
	case "CRDT":
		amt = amt.Abs()
	}
	return *best, amt, true
}

// reconcile compares the bank's balance with Wealthfolio's running cash
// balance and records the result on the mapping (DESIGN.md §10.1). It never
// writes to Wealthfolio. The first gap after the initial import is the
// opening balance to enter manually; later changes raise an issue.
func (e *Engine) reconcile(ctx context.Context, m db.Mapping, client *eb.Client, uid string, psu eb.PSUHeaders, ar *AccountReport) {
	q := e.Store.Q
	now := e.now()
	note := func(msg string) {
		ar.Reconcile = msg
		_ = q.SetReconciliation(ctx, db.SetReconciliationParams{
			BankBalance: m.BankBalance, BankBalanceType: m.BankBalanceType, BankBalanceDate: m.BankBalanceDate,
			WfBalance: m.WfBalance, BalanceGap: m.BalanceGap, ReconciledAt: m.ReconciledAt,
			ReconcileNote: store.Str(msg), BankAccountID: m.BankAccountID,
		})
	}
	attended := psu != nil
	_ = q.InsertAPICall(ctx, db.InsertAPICallParams{BankAccountID: m.BankAccountID, At: ts(now), Kind: "balances", Attended: boolInt(attended)})
	bals, err := client.Balances(ctx, uid, psu)
	if err != nil {
		if errors.Is(err, eb.ErrRateLimited) {
			e.setBackoff(ctx, m.BankAccountID, now.Add(rateLimitBackoff), "rate_limited")
		}
		note("balance not available: " + err.Error())
		return
	}
	bal, bank, ok := pickBalance(bals, m.Currency)
	if !ok {
		note("the bank returned no balance in " + m.Currency)
		return
	}
	if m.WfAccountType == wf.AccountTypeCreditCard {
		bank = bank.Mul(decimal.NewFromInt(m.BalanceSign))
	}
	refDate := bal.ReferenceDate
	if len(refDate) > 10 {
		refDate = refDate[:10]
	}
	if refDate == "" {
		refDate = day(e.today())
	}
	wfBal, err := e.wfBalanceAt(ctx, m, refDate)
	if err != nil {
		note("Wealthfolio balance unavailable: " + err.Error())
		return
	}
	gap := bank.Sub(wfBal)
	ar.Reconcile = "ok"
	if gap.Abs().GreaterThan(e.TuningNow().Tolerance) {
		ar.Reconcile = "gap"
	}
	e.trackGap(ctx, m, gap, ar)
	if err := q.SetReconciliation(ctx, db.SetReconciliationParams{
		BankBalance: store.Str(bank.String()), BankBalanceType: store.Str(bal.BalanceType), BankBalanceDate: store.Str(refDate),
		WfBalance: store.Str(wfBal.String()), BalanceGap: store.Str(gap.String()), ReconciledAt: store.Str(ts(now)),
		BankAccountID: m.BankAccountID,
	}); err != nil {
		e.log().Warn("record reconciliation", "error", err)
	}
}

// trackGap decides whether a gap is news (DESIGN.md §10.1). The first gap is
// the opening balance and is accepted silently. A different gap is reported
// only when the next sync sees it again: a bank balance often counts a row
// a day before the row is listed. A gap back to the value an open issue
// started from closes that issue, and balances that agree close them all.
func (e *Engine) trackGap(ctx context.Context, m db.Mapping, gap decimal.Decimal, ar *AccountReport) {
	q := e.Store.Q
	tol := e.TuningNow().Tolerance
	near := func(s *string) bool {
		if s == nil {
			return false
		}
		v, err := decimal.NewFromString(*s)
		return err == nil && !v.Sub(gap).Abs().GreaterThan(tol)
	}
	g := gap.String()
	accepted, pending := m.AcceptedGap, (*string)(nil)
	issues, err := q.ListOpenAccountIssues(ctx, db.ListOpenAccountIssuesParams{Kind: "balance_gap", BankAccountID: &m.BankAccountID})
	if err != nil {
		e.log().Warn("read gap issues", "error", err)
		return
	}
	closeIssue := func(is db.Issue) {
		_ = q.AcknowledgeIssue(ctx, db.AcknowledgeIssueParams{AcknowledgedAt: store.Str(ts(e.now())), ID: is.ID})
	}
	switch {
	case !gap.Abs().GreaterThan(tol): // the balances agree
		accepted = &g
		for _, is := range issues {
			closeIssue(is)
		}
	case accepted == nil:
		accepted = &g
	case near(accepted):
	default:
		// Back to where an open issue's change started: that issue and every
		// later one (issues are listed oldest first) no longer apply.
		returned := false
		for _, is := range issues {
			if !returned && is.DetailJson != nil && near(store.Str(detailValue(*is.DetailJson, "from"))) {
				returned = true
			}
			if returned {
				closeIssue(is)
			}
		}
		switch {
		case returned:
			accepted = &g
		case near(m.PendingGap):
			e.issue(ctx, "balance_gap", m.BankAccountID, nil, map[string]string{"from": *accepted, "to": g,
				"reason": fmt.Sprintf("the gap between the bank balance and Wealthfolio changed from %s to %s %s", *accepted, g, m.Currency)})
			ar.GapChanged = true
			accepted = &g
		default:
			pending = &g
		}
	}
	if err := q.SetGapState(ctx, db.SetGapStateParams{AcceptedGap: accepted, PendingGap: pending, BankAccountID: m.BankAccountID}); err != nil {
		e.log().Warn("record gap state", "error", err)
	}
}

var errNoRowBalance = errors.New("this account has no per-row running balance in Wealthfolio")

// wfBalanceAt returns Wealthfolio's running cash balance after the last
// POSTED activity on or before date (0 when there is none).
func (e *Engine) wfBalanceAt(ctx context.Context, m db.Mapping, date string) (decimal.Decimal, error) {
	e.WF.UseProfile(deref(m.WfProfileID))
	for page := 0; ; page++ {
		resp, err := e.WF.SearchActivities(ctx, wf.SearchRequest{Page: page, PageSize: 50, AccountIDFilter: []string{m.WfAccountID},
			DateTo: date, Sort: &wf.SortSpec{ID: "date", Desc: true}, IncludeCashBalances: true})
		if err != nil {
			return decimal.Decimal{}, err
		}
		for _, row := range resp.Data {
			if row.Status != wf.StatusPosted {
				continue
			}
			if d := wf.LocalDay(row.Date, e.Location); d != "" && d > date {
				continue
			}
			if row.CashBalance == nil || row.CashBalanceScope == nil || *row.CashBalanceScope != "ROW" {
				return decimal.Decimal{}, errNoRowBalance
			}
			if row.CashBalanceCurrency != nil && !strings.EqualFold(*row.CashBalanceCurrency, m.Currency) {
				return decimal.Decimal{}, fmt.Errorf("Wealthfolio balance is in %s, not %s", *row.CashBalanceCurrency, m.Currency)
			}
			return decimal.NewFromString(*row.CashBalance)
		}
		if len(resp.Data) < 50 {
			return decimal.Zero, nil
		}
	}
}
