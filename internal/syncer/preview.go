package syncer

import (
	"context"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// Preview is the dry-run outcome for one account (DESIGN.md §10.2). It holds
// amounts and counterparties, so it is never stored in run reports.
type Preview struct {
	Creates  []PreviewRow
	Promotes int
	Updates  int
	Voids    int
	Held     int
	// OpeningOffered: the import can create the opening balance; otherwise
	// OpeningReason says why not.
	OpeningOffered bool
	OpeningReason  string
	// When offered: the bank balance used ("CLBD 100.00 EUR on 2026-11-17"),
	// the activity the import would create, and whether the balance is an
	// expected one (XPCD), which may count pending payments not listed.
	OpeningBalance string
	OpeningAmount  string
	OpeningType    string
	OpeningApprox  bool
}

// PreviewRow is one activity a sync would create.
type PreviewRow struct {
	Record   normalize.Record
	Overlaps []wf.ActivityDetails // existing activities without a bank id that look the same; Date is their local day
	// Suggested: one overlap and this row are each other's unique closest
	// match, so the row is pre-selected for exclusion.
	Suggested bool
}

// directionOf maps a Wealthfolio cash activity type to a bank direction.
func directionOf(activityType string) string {
	switch activityType {
	case wf.TypeDeposit, wf.TypeCredit, "TRANSFER_IN", "INTEREST", "DIVIDEND":
		return normalize.Credit
	default:
		return normalize.Debit
	}
}

// buildPreview summarises a plan and finds likely overlaps with activities
// already in Wealthfolio that were not imported by the sidecar.
func (e *Engine) buildPreview(ctx context.Context, m db.Mapping, p Plan, from, to string) (*Preview, error) {
	pv := &Preview{}
	var creates []normalize.Record
	for _, a := range p.Actions {
		switch a.Kind {
		case ActCreate:
			if a.Rec != nil {
				creates = append(creates, *a.Rec)
			}
		case ActPromote:
			pv.Promotes++
		case ActUpdatePending, ActRedate:
			pv.Updates++
		case ActVoid:
			pv.Voids++
		case ActConflict:
			pv.Held++
		}
	}
	sort.SliceStable(creates, func(i, j int) bool { return creates[i].Date < creates[j].Date })

	e.WF.UseProfile(deref(m.WfProfileID))
	rows, err := e.WF.SearchAll(ctx, wf.SearchRequest{AccountIDFilter: []string{m.WfAccountID},
		DateFrom: shiftDay(from, -3), DateTo: shiftDay(to, 3)})
	if err != nil {
		return nil, err
	}
	// Activities this bank account imported itself are never duplicated. Those
	// of another bank account are candidates: it may be this very account
	// under an earlier identity (re-authorisation, §5.1).
	own := ""
	if acct, err := e.Store.Q.GetBankAccount(ctx, m.BankAccountID); err == nil {
		own = "eb:" + normalize.ShortAccount(normalize.AccountKey(acct.IdentificationHash, m.Currency)) + ":"
	}
	var foreign []wf.ActivityDetails
	for _, r := range rows {
		if r.SourceSystem != nil && *r.SourceSystem == "ENABLE_BANKING" && r.SourceRecordID != nil && strings.HasPrefix(*r.SourceRecordID, own) {
			continue
		}
		if d := wf.LocalDay(r.Date, e.Location); r.Status == wf.StatusPosted && r.Amount != nil && d != "" {
			r.Date = d
			foreign = append(foreign, r)
		}
	}
	for _, rec := range creates {
		row := PreviewRow{Record: rec}
		for _, f := range foreign {
			amt, err := decimal.NewFromString(*f.Amount)
			if err != nil || !amt.Abs().Equal(rec.Amount) || directionOf(f.ActivityType) != rec.Direction {
				continue
			}
			if absDays(f.Date, rec.Date) <= 2 {
				row.Overlaps = append(row.Overlaps, f)
			}
		}
		pv.Creates = append(pv.Creates, row)
	}
	suggest(pv.Creates)
	return pv, nil
}

// suggest pre-selects rows for exclusion. Bank rows with the same day,
// amount, direction and words are interchangeable and form one group, as do
// overlapping activities with the same day, amount, type and words. A bank
// group and an activity group whose closest match is each other, and no other
// group, pre-select as many rows of the bank group as the activity group has.
// Closest means fewest days apart, then most words shared. Anything else is
// shown but left unticked.
func suggest(rows []PreviewRow) {
	type closeness struct{ days, shared int }
	better := func(a, b closeness) bool { return a.days < b.days || (a.days == b.days && a.shared > b.shared) }
	type best struct {
		c     closeness
		group string
		n     int // groups at c
	}
	consider := func(b *best, c closeness, group string) {
		switch {
		case b.n == 0 || better(c, b.c):
			*b = best{c, group, 1}
		case c == b.c && group != b.group:
			b.n++
		}
	}

	bankGroup := make([]string, len(rows))
	bankWords := make([]map[string]bool, len(rows))
	bankSize := map[string]int{}
	for i, r := range rows {
		bankWords[i] = words(bankText(r.Record))
		bankGroup[i] = strings.Join([]string{r.Record.Date, r.Record.Amount.String(), r.Record.Direction, wordKey(bankWords[i])}, "|")
		bankSize[bankGroup[i]]++
	}
	actGroup := func(f wf.ActivityDetails) string {
		amt := deref(f.Amount)
		if d, err := decimal.NewFromString(amt); err == nil {
			amt = d.Abs().String()
		}
		return strings.Join([]string{f.Date, amt, f.ActivityType, wordKey(words(deref(f.Comment)))}, "|")
	}
	actSize := map[string]map[string]bool{}
	bankBest := map[string]*best{}
	actBest := map[string]*best{}
	for i, r := range rows {
		g := bankGroup[i]
		if bankBest[g] == nil {
			bankBest[g] = &best{}
		}
		for _, f := range r.Overlaps {
			a := actGroup(f)
			if actSize[a] == nil {
				actSize[a] = map[string]bool{}
			}
			actSize[a][f.ID] = true
			c := closeness{absDays(f.Date, r.Record.Date), shared(bankWords[i], words(deref(f.Comment)))}
			consider(bankBest[g], c, a)
			if actBest[a] == nil {
				actBest[a] = &best{}
			}
			consider(actBest[a], c, g)
		}
	}
	ticked := map[string]int{}
	for i := range rows {
		g := bankGroup[i]
		b := bankBest[g]
		if b.n != 1 {
			continue
		}
		if a := actBest[b.group]; a == nil || a.n != 1 || a.group != g {
			continue
		}
		if ticked[g] < min(bankSize[g], len(actSize[b.group])) {
			rows[i].Suggested = true
			ticked[g]++
		}
	}
}

// bankText is what describes a bank row, without its ids.
func bankText(r normalize.Record) string {
	return strings.Join(append([]string{r.Counterparty, r.BankTxDescription, r.BankNote}, r.Remittance...), " ")
}

// words returns the distinct words of s of two characters or more, in lower
// case and without accents.
func words(s string) map[string]bool {
	out := map[string]bool{}
	var b strings.Builder
	flush := func() {
		if utf8.RuneCountInString(b.String()) >= 2 {
			out[b.String()] = true
		}
		b.Reset()
	}
	for _, r := range norm.NFD.String(strings.ToLower(s)) {
		switch {
		case unicode.Is(unicode.Mn, r):
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		default:
			flush()
		}
	}
	flush()
	return out
}

func wordKey(w map[string]bool) string {
	keys := make([]string, 0, len(w))
	for k := range w {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, " ")
}

func shared(a, b map[string]bool) int {
	n := 0
	for k := range a {
		if b[k] {
			n++
		}
	}
	return n
}

func shiftDay(d string, n int) string {
	t, err := parseDay(d)
	if err != nil {
		return d
	}
	return day(t.AddDate(0, 0, n))
}

// SkipRecords marks records as excluded by the user, so syncs never import
// them (DESIGN.md §10.2).
func (e *Engine) SkipRecords(ctx context.Context, bankAccountID int64, recs []normalize.Record) (int, error) {
	ctx, release, err := e.acquireLease(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	return e.skipRecords(ctx, bankAccountID, recs)
}

// skipRecords records exclusions; the caller holds the lease.
func (e *Engine) skipRecords(ctx context.Context, bankAccountID int64, recs []normalize.Record) (int, error) {
	q := e.Store.Q
	m, err := q.GetMapping(ctx, bankAccountID)
	if err != nil {
		return 0, err
	}
	acct, err := q.GetBankAccount(ctx, bankAccountID)
	if err != nil {
		return 0, err
	}
	x := &executor{e: e, m: m, accountKey: normalize.AccountKey(acct.IdentificationHash, m.Currency),
		ar: &AccountReport{Skipped: map[string]int{}}, now: e.now()}
	n := 0
	for _, r := range recs {
		existing, err := q.GetLedgerEntryByRecord(ctx, db.GetLedgerEntryByRecordParams{BankAccountID: bankAccountID, RecordID: r.ID})
		var entry *db.LedgerEntry
		if err == nil {
			if existing.WfActivityID != nil {
				continue // already imported: deleting it is up to the user in Wealthfolio
			}
			entry = &existing
		}
		if err := x.save(ctx, entry, r, StateSkippedByUser, nil); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
