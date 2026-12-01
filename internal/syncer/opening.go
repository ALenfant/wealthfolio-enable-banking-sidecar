package syncer

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/shopspring/decimal"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfwrite"
)

// OpeningRecordID is the record id of the opening balance activity, under the
// account's source record prefix (eb:<short>:opening).
const OpeningRecordID = "opening"

// Opening describes an opening balance activity created after a first import.
type Opening struct {
	Amount string `json:"amount"`
	Type   string `json:"type"`
	Date   string `json:"date"`
}

// openingRequest is what the import run knows for the opening balance.
type openingRequest struct {
	firstImport bool
	excluded    int
	accountKey  string
	prefetch    *Prefetch
}

// openingPlan is what the checks shared by the preview and the import settle.
type openingPlan struct {
	bal     eb.Balance
	bank    decimal.Decimal
	refDate string
	date    string // the opening's date: the day before the earliest transaction
	src     string
	approx  bool // an expected balance (XPCD): bank is net of the listed pending rows, but it may count unlisted ones
}

// openingBalance picks the balance an opening is computed from: the closing
// booked balance (CLBD), else the expected balance (XPCD). ok is false when
// neither exists in the currency; best is then the type pickBalance prefers.
func openingBalance(bals []eb.Balance, currency string) (bal eb.Balance, amount decimal.Decimal, best string, ok bool) {
	for _, typ := range []string{"CLBD", "XPCD"} {
		var only []eb.Balance
		for _, b := range bals {
			if strings.EqualFold(b.BalanceType, typ) {
				only = append(only, b)
			}
		}
		if b, amt, found := pickBalance(only, currency); found {
			return b, amt, "", true
		}
	}
	b, _, found := pickBalance(bals, currency)
	if !found {
		return eb.Balance{}, decimal.Decimal{}, "", false
	}
	return eb.Balance{}, decimal.Decimal{}, b.BalanceType, false
}

// describe is how the preview and the opening's note name the bank balance.
func (p openingPlan) describe(currency string) string {
	return fmt.Sprintf("%s %s %s on %s", strings.ToUpper(p.bal.BalanceType), strings.TrimSpace(p.bal.BalanceAmount.Amount), currency, p.refDate)
}

// openingChecks applies the conditions the preview and the import share
// (DESIGN.md §10.1). earliest is the earliest booked transaction date.
func (e *Engine) openingChecks(ctx context.Context, m db.Mapping, accountKey string, firstImport bool, pf *Prefetch,
	skipped map[string]int, earliest string) (openingPlan, string) {
	var p openingPlan
	switch {
	case !firstImport:
		return p, "only a first import creates the opening balance"
	case m.WfAccountType != wf.AccountTypeCash:
		return p, "not created for credit card accounts: enter it yourself"
	case pf == nil:
		return p, "only an import from the preview creates the opening balance"
	case pf.BalanceErr != "":
		return p, "the bank balance could not be read with the preview: " + pf.BalanceErr
	}
	var ok bool
	var best string
	p.bal, p.bank, best, ok = openingBalance(pf.Balances, m.Currency)
	switch {
	case !ok && best == "":
		return p, "the bank returned no balance in " + m.Currency
	case !ok:
		return p, fmt.Sprintf("the bank balance (%s) is neither a closing booked nor an expected balance", best)
	case len(p.bal.ReferenceDate) < 10:
		return p, "the bank balance has no reference date"
	}
	p.refDate = p.bal.ReferenceDate[:10]
	p.approx = strings.EqualFold(p.bal.BalanceType, "XPCD")
	if p.approx {
		recs, _ := normalize.Normalize(pf.Txs, normalize.Options{AccountKey: accountKey, IncludePending: true, Currency: m.Currency})
		for _, r := range recs {
			switch {
			case r.Booked():
			case r.Direction == normalize.Credit:
				p.bank = p.bank.Sub(r.Amount)
			default:
				p.bank = p.bank.Add(r.Amount)
			}
		}
	}
	n := 0
	for _, reason := range []string{normalize.SkipBadAmount, normalize.SkipNoDate, normalize.SkipOtherCurrency, normalize.SkipNoDirection} {
		n += skipped[reason]
	}
	if n > 0 {
		return p, "some transactions could not be imported (unreadable), so the balance would be wrong"
	}
	p.src = normalize.SourceRecordID(accountKey, OpeningRecordID)
	prefix := strings.TrimSuffix(p.src, OpeningRecordID)
	e.WF.UseProfile(deref(m.WfProfileID))
	rows, err := e.WF.SearchAll(ctx, wf.SearchRequest{AccountIDFilter: []string{m.WfAccountID}})
	if err != nil {
		return p, "could not read the Wealthfolio account: " + err.Error()
	}
	for _, row := range rows {
		if row.SourceRecordID != nil && *row.SourceRecordID == p.src {
			return p, "an opening balance already exists"
		}
		if row.SourceSystem == nil || *row.SourceSystem != "ENABLE_BANKING" || row.SourceRecordID == nil ||
			!strings.HasPrefix(*row.SourceRecordID, prefix) {
			return p, "the Wealthfolio account has other activities: enter the opening balance yourself"
		}
	}
	start, err := parseDay(earliest)
	if err != nil {
		return p, "no transaction to date it from"
	}
	p.date = day(start.AddDate(0, 0, -1))
	if p.refDate < p.date {
		return p, fmt.Sprintf("the bank balance (%s) is older than the imported transactions", p.refDate)
	}
	return p, ""
}

// openingOffer says, for a first-import preview, whether its import can
// create the opening balance.
func (e *Engine) openingOffer(ctx context.Context, m db.Mapping, accountKey string, pf *Prefetch, skipped map[string]int, pv *Preview) {
	earliest := ""
	for _, c := range pv.Creates {
		if c.Record.Booked() && (earliest == "" || c.Record.Date < earliest) {
			earliest = c.Record.Date
		}
	}
	p, reason := e.openingChecks(ctx, m, accountKey, true, pf, skipped, earliest)
	if reason != "" {
		pv.OpeningReason = reason
		return
	}
	wfBal, err := e.wfBalanceAt(ctx, m, p.refDate)
	if err != nil {
		pv.OpeningReason = "Wealthfolio balance unavailable: " + err.Error()
		return
	}
	for _, c := range pv.Creates {
		if !c.Record.Booked() || c.Record.Date > p.refDate {
			continue
		}
		if c.Record.Direction == normalize.Credit {
			wfBal = wfBal.Add(c.Record.Amount)
		} else {
			wfBal = wfBal.Sub(c.Record.Amount)
		}
	}
	gap := p.bank.Sub(wfBal)
	pv.OpeningOffered, pv.OpeningApprox, pv.OpeningBalance = true, p.approx, p.describe(m.Currency)
	if gap.Abs().GreaterThan(e.TuningNow().Tolerance) {
		pv.OpeningAmount, pv.OpeningType = gap.Abs().String(), wf.TypeDeposit
		if gap.IsNegative() {
			pv.OpeningType = wf.TypeWithdrawal
		}
	}
}

// openingDeposit creates the activity that brings Wealthfolio's balance to the
// bank's after a first import (DESIGN.md §10.1). The bank balance is the one
// read with the preview, at the same time as the imported transactions: a
// closing booked balance (CLBD) covers its whole reference day; an expected
// one (XPCD) is used only when there is none, and may count pending payments. It
// returns the activity, or why none was created ("" when there is no gap).
func (e *Engine) openingDeposit(ctx context.Context, m db.Mapping, req openingRequest, ar *AccountReport) (*Opening, string) {
	if req.excluded > 0 || ar.Invalid > 0 || ar.Conflicts > 0 || ar.WriteFailed > 0 {
		if req.firstImport && m.WfAccountType == wf.AccountTypeCash {
			return nil, "some transactions were not imported (excluded, invalid or held), so the balance would be wrong"
		}
	}
	first, _ := e.Store.Q.EarliestBookedDate(ctx, m.BankAccountID)
	firstDay, _ := first.(string)
	p, reason := e.openingChecks(ctx, m, req.accountKey, req.firstImport, req.prefetch, ar.Skipped, firstDay)
	if reason != "" {
		return nil, reason
	}
	bank, refDate, date, src := p.bank, p.refDate, p.date, p.src
	wfBal, err := e.wfBalanceAt(ctx, m, refDate)
	if err != nil {
		return nil, "Wealthfolio balance unavailable: " + err.Error()
	}
	gap := bank.Sub(wfBal)
	if gap.Abs().LessThanOrEqual(e.TuningNow().Tolerance) {
		return nil, ""
	}
	typ := wf.TypeDeposit
	if gap.IsNegative() {
		typ = wf.TypeWithdrawal
	}
	amount := gap.Abs().String()
	kind := "closing balance"
	if p.approx {
		kind = "expected balance"
	}
	notes := fmt.Sprintf("Opening balance (bank %s %s)", kind, strings.TrimPrefix(p.describe(m.Currency), strings.ToUpper(p.bal.BalanceType)+" "))
	act, err := e.W.Create(ctx, wfwrite.CreateOpening, wf.NewActivity{
		AccountID: m.WfAccountID, ActivityType: typ, ActivityDate: date, Amount: amount, Currency: m.Currency,
		Status: wf.StatusPosted, Notes: &notes, SourceSystem: "ENABLE_BANKING", SourceRecordID: src,
		IdempotencyKey: wf.SourceRecordKey(m.WfAccountID, src), Metadata: `{"opening_balance":true}`,
	})
	if errors.Is(err, wf.ErrDuplicate) {
		return nil, "an opening balance already exists"
	}
	if err != nil {
		return nil, "could not create it: " + err.Error()
	}
	if err := e.Store.Q.SetOpening(ctx, db.SetOpeningParams{OpeningWfActivityID: &act.ID, BankAccountID: m.BankAccountID}); err != nil {
		e.log().Warn("record opening balance", "error", err)
	}
	return &Opening{Amount: amount, Type: typ, Date: date}, ""
}
