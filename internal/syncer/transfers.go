package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfwrite"
)

// TransferRule decides which ledger entries are the two sides of one
// transfer between synced accounts (DESIGN.md §7.4).
type TransferRule struct {
	Keywords   []string // a description must hold one of these as a whole word
	WindowDays int      // most days between the two sides
	Since      string   // RFC 3339; only entries first seen at or after it are converted ("" = any)
	From       string   // YYYY-MM-DD; earlier entries compete but are not converted ("" = any)
	// ReadTo is, by profile, the last day every cash account was completely
	// read up to. A competitor may be dated up to WindowDays after a leg, so
	// a leg converts only once ReadTo reaches its date plus WindowDays.
	// Nil = no limit.
	ReadTo map[string]string
}

// TransferLeg is one ledger entry that may be a side of a transfer.
type TransferLeg struct {
	EntryID       int64
	BankAccountID int64
	ActivityID    string
	Profile       string // Wealthfolio profile
	WFAccount     string
	Currency      string
	Date          string // YYYY-MM-DD
	Amount        decimal.Decimal
	Debit         bool
	Pending       bool
	Linked        bool
	FirstSeenAt   string
	Description   []string
}

// TransferPair is a withdrawal and the deposit it pays.
type TransferPair struct {
	Out, In TransferLeg
}

// FindTransferPairs returns the pairs that are certain: each side has
// exactly one possible other side among every unlinked entry whose
// description has a transfer word, pending ones and ones older than
// Since included. Only posted entries first seen since Since are paired.
// Pairs are ordered by the withdrawal's date, then entry.
func FindTransferPairs(legs []TransferLeg, rule TransferRule) []TransferPair {
	var pool []TransferLeg
	for _, l := range legs {
		// A leg without a stored description (a rebuilt entry) may be a transfer.
		if !l.Linked && (len(l.Description) == 0 || hasTransferWord(l.Description, rule.Keywords)) {
			pool = append(pool, l)
		}
	}
	others := func(l TransferLeg) []TransferLeg {
		var out []TransferLeg
		for _, o := range pool {
			if o.Debit != l.Debit && o.BankAccountID != l.BankAccountID && o.WFAccount != l.WFAccount &&
				o.Profile == l.Profile && o.Currency == l.Currency && o.Amount.Equal(l.Amount) &&
				daysApart(o.Date, l.Date) <= rule.WindowDays {
				out = append(out, o)
			}
		}
		return out
	}
	convertible := func(l TransferLeg) bool {
		if l.Pending || len(l.Description) == 0 || (rule.Since != "" && l.FirstSeenAt < rule.Since) || l.Date < rule.From {
			return false
		}
		if rule.ReadTo != nil {
			if to, ok := rule.ReadTo[l.Profile]; !ok || shiftDay(l.Date, rule.WindowDays) > to {
				return false
			}
		}
		return true
	}
	var pairs []TransferPair
	for _, out := range pool {
		if !out.Debit || !convertible(out) {
			continue
		}
		ins := others(out)
		if len(ins) != 1 || !convertible(ins[0]) {
			continue
		}
		if back := others(ins[0]); len(back) != 1 || back[0].EntryID != out.EntryID {
			continue
		}
		pairs = append(pairs, TransferPair{Out: out, In: ins[0]})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].Out.Date != pairs[j].Out.Date {
			return pairs[i].Out.Date < pairs[j].Out.Date
		}
		return pairs[i].Out.EntryID < pairs[j].Out.EntryID
	})
	return pairs
}

// hasTransferWord reports whether a description line holds one of the
// keywords as a whole word, ignoring case. Letters and digits both belong
// to a word, so "VIR123" is not "VIR".
func hasTransferWord(lines, keywords []string) bool {
	for _, line := range lines {
		for _, w := range strings.FieldsFunc(line, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			for _, k := range keywords {
				if strings.EqualFold(w, k) {
					return true
				}
			}
		}
	}
	return false
}

// daysApart is the number of days between two YYYY-MM-DD dates; an
// unreadable date is treated as far apart.
func daysApart(a, b string) int {
	ta, errA := time.Parse(time.DateOnly, a)
	tb, errB := time.Parse(time.DateOnly, b)
	if errA != nil || errB != nil {
		return 1 << 30
	}
	d := int(ta.Sub(tb).Hours() / 24)
	if d < 0 {
		d = -d
	}
	return d
}

// recordDescription returns the description lines of a stored record.
func recordDescription(recordJSON string) ([]string, error) {
	var r struct {
		Remittance []string `json:"remittance"`
	}
	err := json.Unmarshal([]byte(recordJSON), &r)
	return r.Remittance, err
}

// TransferReport counts what transfer linking did in one run.
type TransferReport struct {
	Linked      int  `json:"linked"`
	Skipped     int  `json:"skipped,omitempty"` // a side changed or was deleted in Wealthfolio since it was written
	Retry       int  `json:"retry,omitempty"`   // a side could not be read from Wealthfolio; tried again next run
	Failed      int  `json:"failed,omitempty"`
	Unsupported bool `json:"unsupported,omitempty"` // Wealthfolio is too old to convert
}

// transferLookbackDays bounds the entries read for pairing; a side older
// than this is never waited for.
const transferLookbackDays = 60

// IssueTransferLink is the issue raised when Wealthfolio refuses a conversion.
const IssueTransferLink = "transfer_link"

// linkTransfers converts the certain pairs of transfers between synced
// accounts into linked Wealthfolio transfers (DESIGN.md §7.4). It returns
// nil when linking is off.
func (e *Engine) linkTransfers(ctx context.Context, wfVersion string) *TransferReport {
	t := e.TuningNow()
	if !t.TransfersLink {
		return nil
	}
	rep := &TransferReport{}
	if !wf.SupportsTransferConvert(wfVersion) {
		rep.Unsupported = true
		e.log().Warn("transfer linking needs a newer Wealthfolio", "version", wfVersion, "required", wf.TransferConvertVersion)
		return rep
	}
	q := e.Store.Q
	// Entries up to a window before the oldest convertible day are read too:
	// they can make a pair at that edge ambiguous.
	convertFrom := e.today().AddDate(0, 0, -transferLookbackDays)
	rows, err := q.ListTransferCandidates(ctx, day(convertFrom.AddDate(0, 0, -t.TransferWindowDays)))
	if err != nil {
		e.log().Warn("read transfer candidates", "error", err)
		return rep
	}
	legs := make([]TransferLeg, 0, len(rows))
	for _, r := range rows {
		amt, err := decimal.NewFromString(r.Amount)
		if err != nil {
			continue
		}
		desc, _ := recordDescription(r.RecordJson)
		legs = append(legs, TransferLeg{EntryID: r.ID, BankAccountID: r.BankAccountID, ActivityID: deref(r.WfActivityID),
			Profile: deref(r.WfProfileID), WFAccount: r.WfAccountID, Currency: r.Currency, Date: r.TxDate, Amount: amt,
			Debit: r.Direction == normalize.Debit, Pending: r.Status == wf.StatusPending, Linked: r.TransferLinkedAt != nil,
			FirstSeenAt: r.FirstSeenAt, Description: desc})
	}
	readTo := map[string]string{}
	profiles, err := q.ProfilesReadTo(ctx)
	if err != nil {
		e.log().Warn("read transfer coverage", "error", err)
		return rep
	}
	for _, p := range profiles {
		readTo[p.Profile] = p.ReadTo
	}
	pairs := FindTransferPairs(legs, TransferRule{Keywords: t.TransferKeywords,
		WindowDays: t.TransferWindowDays, Since: t.TransfersSince, From: day(convertFrom), ReadTo: readTo})
	sort.SliceStable(pairs, func(i, j int) bool { return pairs[i].Out.Profile < pairs[j].Out.Profile })
	for _, p := range pairs {
		if ctx.Err() != nil {
			break
		}
		e.convertPair(ctx, p, rep)
	}
	return rep
}

// convertPair converts a pair through the writer, which leaves it alone if
// either side may be the user's. A pair found converted already (earlier,
// but not recorded) is adopted side by side.
func (e *Engine) convertPair(ctx context.Context, p TransferPair, rep *TransferReport) {
	q := e.Store.Q
	if open, err := q.OpenIssueExistsForEntry(ctx, db.OpenIssueExistsForEntryParams{Kind: IssueTransferLink, LedgerEntryID: &p.Out.EntryID}); err != nil || open {
		return // refused before: wait until the user hides the issue
	}
	e.WF.UseProfile(p.Out.Profile)
	var acts [2]*wf.ActivityDetails
	for i, l := range []TransferLeg{p.Out, p.In} {
		act, err := e.WF.GetActivity(ctx, l.ActivityID)
		if errors.Is(err, wf.ErrNotFound) {
			rep.Skipped++
			return
		}
		if err != nil {
			rep.Retry++
			e.log().Warn("read transfer side", "bank_account", l.BankAccountID, "error", safeError(err))
			return
		}
		acts[i] = act
	}
	if convertedTogether(acts[0], acts[1]) {
		for _, l := range []TransferLeg{p.Out, p.In} {
			if _, err := e.W.Adopt(ctx, l.ActivityID); err != nil {
				rep.Retry++
				e.log().Warn("adopt transfer side", "bank_account", l.BankAccountID, "error", safeError(err))
				return
			}
		}
		e.recordPair(ctx, p, rep)
		return
	}
	res, err := e.W.ConvertTransfer(ctx, p.Out.ActivityID, p.In.ActivityID, p.Out.WFAccount, p.In.WFAccount)
	if err != nil {
		rep.Retry++
		e.log().Warn("convert transfer", "from_bank_account", p.Out.BankAccountID, "error", safeError(err))
		return
	}
	switch res.Outcome {
	case wfwrite.Written:
		e.recordPair(ctx, p, rep)
	case wfwrite.Conflict:
		rep.Retry++ // a side changed meanwhile: decided again next run
	case wfwrite.Failed:
		rep.Failed++
		e.log().Warn("convert transfer", "from_bank_account", p.Out.BankAccountID, "to_bank_account", p.In.BankAccountID,
			"error", safeError(res.Err))
		e.issue(ctx, IssueTransferLink, p.Out.BankAccountID, &p.Out.EntryID, map[string]string{
			"to_bank_account": strconv.FormatInt(p.In.BankAccountID, 10),
			"reason":          "Wealthfolio refused to turn this transfer into a linked pair; hide this issue to try again on the next sync",
		})
	default:
		rep.Skipped++
		e.log().Debug("transfer left as is", "from_bank_account", p.Out.BankAccountID, "reasons", res.Reasons, "error", res.Err)
	}
}

// recordPair marks both entries as converted. If that fails, the next run
// finds the pair converted in Wealthfolio and records it then.
func (e *Engine) recordPair(ctx context.Context, p TransferPair, rep *TransferReport) {
	now := ts(e.now())
	err := e.Store.Tx(ctx, func(q *db.Queries) error {
		if err := q.MarkTransferLinked(ctx, db.MarkTransferLinkedParams{TransferLinkedAt: &now, ID: p.Out.EntryID}); err != nil {
			return err
		}
		return q.MarkTransferLinked(ctx, db.MarkTransferLinkedParams{TransferLinkedAt: &now, ID: p.In.EntryID})
	})
	if err != nil {
		rep.Failed++
		e.log().Error("record converted transfer", "error", err)
		return
	}
	rep.Linked++
}

// convertedTogether reports whether two activities are the two sides of one
// linked transfer.
func convertedTogether(out, in *wf.ActivityDetails) bool {
	return linked(out) && linked(in) && *out.SourceGroupID == *in.SourceGroupID &&
		out.ActivityType == wf.TypeTransferOut && in.ActivityType == wf.TypeTransferIn
}

// safeError describes a Wealthfolio error without its message, which may
// quote the activity.
func safeError(err error) string {
	var apiErr *wf.APIError
	if errors.As(err, &apiErr) {
		return fmt.Sprintf("HTTP %d %s", apiErr.Status, apiErr.ErrorCode)
	}
	return err.Error()
}
