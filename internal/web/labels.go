package web

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/connect"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
)

// consent describes a connection's consent for display.
type consent struct {
	Text  string
	Class string // badge class: ok, warn, err or ""
	Renew bool   // offer to re-authorise
}

// consentRenewDays is how close to its end a consent offers renewal.
const consentRenewDays = 14

// consentOf describes a connection's status and end of validity; days are
// counted in now's location.
func consentOf(status, validUntil string, now time.Time) consent {
	switch status {
	case "AUTHORIZED":
	case "EXPIRED":
		return consent{Text: "consent expired", Class: "err", Renew: true}
	case "REVOKED":
		return consent{Text: "access revoked at the bank", Class: "err", Renew: true}
	case "CLOSED":
		return consent{Text: "disconnected", Renew: true}
	default:
		return consent{Text: "consent " + status, Class: "err", Renew: true}
	}
	until, err := time.Parse(time.RFC3339, validUntil)
	if err != nil {
		return consent{Text: "consent active", Class: "ok"}
	}
	if !until.After(now) {
		return consent{Text: "consent expired", Class: "err", Renew: true}
	}
	days := daysBetween(now, until.In(now.Location()))
	switch {
	case days == 0:
		return consent{Text: "consent expires today", Class: "warn", Renew: true}
	case days == 1:
		return consent{Text: "consent expires tomorrow", Class: "warn", Renew: true}
	case days <= consentRenewDays:
		return consent{Text: fmt.Sprintf("consent expires in %d days", days), Class: "warn", Renew: true}
	}
	return consent{Text: "consent until " + until.In(now.Location()).Format(time.DateOnly), Class: "ok"}
}

// daysBetween counts calendar days from a to b.
func daysBetween(a, b time.Time) int {
	da := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, time.UTC)
	db := time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
	return int(db.Sub(da).Hours() / 24)
}

// reasonTexts explain why an account was skipped in a run.
var reasonTexts = map[string]string{
	"mapping_moved":          "its Wealthfolio account changed: map it again",
	"consent":                "the bank consent is not valid: re-authorise the bank",
	"mapping_invalid":        "the Wealthfolio account cannot receive activities",
	"backfill":               "waiting for its first import, which runs only when you start it",
	"preview_required":       "waiting for its first import preview",
	"backoff":                "waiting before asking the bank again",
	"rate_limited":           "the bank's daily request limit was reached",
	"vanish_guard":           "paused: imported activities vanished from Wealthfolio",
	"breaker":                "paused: possible duplicates held back",
	syncer.IssueHistoryEmpty: "the first import returned no transactions",
}

func reasonText(reason string) string {
	if t, ok := reasonTexts[reason]; ok {
		return t
	}
	return reason
}

// skipTexts explain why bank transactions were not imported.
var skipTexts = map[string]string{
	normalize.SkipZeroAmount:    "zero amount",
	normalize.SkipBadAmount:     "unreadable amount",
	normalize.SkipNoDate:        "no date",
	normalize.SkipStatus:        "unsupported status",
	normalize.SkipOtherCurrency: "other currency",
	normalize.SkipNoDirection:   "no credit or debit indicator",
	"outside_window":            "before the start date",
	"duplicate_id":              "duplicate bank id",
}

// runSummary says what a run did to one account, naming non-zero counts only.
func runSummary(a syncer.AccountReport) string {
	var parts []string
	add := func(n int, what string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, what))
		}
	}
	add(a.Created, "new")
	add(a.Promoted, "pending now booked")
	add(a.PendingUpd, "pending updated")
	add(a.Confirmed, "updated")
	add(a.Voided, "cancelled pending removed")
	add(a.Redated, "moved to the bank's new date")
	add(a.Rekeyed, "linked under the bank's new ids")
	add(a.Conflicts, "need your decision")
	add(a.Invalid, "could not be imported")
	add(a.WriteFailed, "failed to write")
	add(a.DeletedInWF, "deleted in Wealthfolio")
	add(a.UserEdited, "edited by you, kept")
	keys := make([]string, 0, len(a.Skipped))
	for k := range a.Skipped {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if a.Skipped[keys[i]] != a.Skipped[keys[j]] {
			return a.Skipped[keys[i]] > a.Skipped[keys[j]]
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys {
		text := skipTexts[k]
		if text == "" {
			text = k
		}
		add(a.Skipped[k], "skipped: "+text)
	}
	s := strings.Join(parts, ", ")
	if s == "" {
		s = "nothing new"
	}
	if a.Unchanged > 0 {
		s += fmt.Sprintf(" (%d unchanged)", a.Unchanged)
	}
	return s
}

// statusTexts and statusClasses describe run and account statuses.
var (
	statusTexts   = map[string]string{syncer.StatusOK: "OK", syncer.StatusPartial: "partly done", syncer.StatusError: "failed", syncer.StatusSkipped: "skipped"}
	statusClasses = map[string]string{syncer.StatusOK: "ok", syncer.StatusPartial: "warn", syncer.StatusError: "err"}
)

func statusText(s string) string {
	if t, ok := statusTexts[s]; ok {
		return t
	}
	if s == "" {
		return "running"
	}
	return s
}

// plural writes n and the noun, adding an s unless n is 1.
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// syncMessage sums up an attended run.
func syncMessage(rep *syncer.Report) string {
	created, into, needPreview, failed := 0, 0, 0, 0
	for _, a := range rep.Accounts {
		created += a.Created
		if a.Created > 0 {
			into++
		}
		switch {
		case a.Reason == "preview_required":
			needPreview++
		case a.Status == syncer.StatusError || a.Status == syncer.StatusPartial || a.Status == syncer.StatusSkipped:
			failed++
		}
	}
	msg := "Sync finished: nothing new."
	if created > 0 {
		msg = fmt.Sprintf("Imported %s into %s.", plural(created, "transaction"), plural(into, "account"))
	}
	if needPreview > 0 {
		verb := "wait"
		if needPreview == 1 {
			verb = "waits"
		}
		msg += fmt.Sprintf(" %s %s for its first import: open Accounts.", plural(needPreview, "account"), verb)
	}
	if failed > 0 {
		msg += fmt.Sprintf(" %s had a problem: see below.", plural(failed, "account"))
	}
	return msg
}

// previewSummary says what importing a preview would do.
func previewSummary(pv *syncer.Preview) string {
	var parts []string
	if n := len(pv.Creates); n > 0 {
		parts = append(parts, plural(n, "new transaction"))
	}
	if pv.Promotes > 0 {
		parts = append(parts, plural(pv.Promotes, "pending payment")+" now booked")
	}
	if pv.Voids > 0 {
		parts = append(parts, plural(pv.Voids, "cancelled pending payment")+" to remove")
	}
	if pv.Held == 1 {
		parts = append(parts, "1 needs your decision (see Issues)")
	} else if pv.Held > 1 {
		parts = append(parts, fmt.Sprintf("%d need your decision (see Issues)", pv.Held))
	}
	if len(parts) == 0 {
		return "Nothing new to import."
	}
	return strings.Join(parts, ", ") + "."
}

// activityTypeText writes a Wealthfolio activity type in words.
func activityTypeText(t string) string {
	return strings.ReplaceAll(strings.ToLower(t), "_", " ")
}

// importMessage sums up the import of a preview: the flash key ("msg" or
// "err") and its text. leftOut counts the rows the user left out.
func importMessage(rep *syncer.Report, leftOut int, currency string) (string, string) {
	created, extra, partial := 0, "", false
	for _, a := range rep.Accounts {
		if a.Status == syncer.StatusPartial {
			partial = true
		}
		if a.Status == syncer.StatusError || a.Status == syncer.StatusSkipped {
			why := a.Error
			if a.Reason != "" {
				why = reasonText(a.Reason)
			}
			return "err", "Nothing imported: " + strings.TrimSuffix(why, ".") + "."
		}
		created += a.Created
		switch {
		case a.Opening != nil:
			extra += fmt.Sprintf(" Opening balance: a %s of %s %s on %s.", strings.ToLower(a.Opening.Type), a.Opening.Amount, currency, a.Opening.Date)
		case a.OpeningSkipped != "":
			extra += " Opening balance not created: " + strings.TrimSuffix(a.OpeningSkipped, ".") + "."
		}
	}
	msg := "Imported " + plural(created, "transaction")
	if leftOut > 0 {
		msg += fmt.Sprintf("; %d left out", leftOut)
	}
	if partial {
		return "err", msg + "." + extra + " Some transactions could not be imported: see the run below."
	}
	return "msg", msg + "." + extra
}

// resolvedTexts confirm each resolution on the Issues page.
var resolvedTexts = map[string]string{
	syncer.ResolveSkip:               "Skipped: this transaction will not be imported.",
	syncer.ResolveCreate:             "Imported as a new activity.",
	syncer.ResolveMatch:              "Matched to the pending transaction, which is updated in Wealthfolio.",
	syncer.ResolveAccept:             "The bank's amount, date and status are now in Wealthfolio.",
	syncer.ResolveAcceptRemoveSplits: "The bank's amount, date and status are now in Wealthfolio; the splits were deleted.",
	syncer.ResolveKeep:               "Wealthfolio's version is kept.",
	syncer.ResolveSame:               "Linked to the activity already imported; nothing new was imported.",
	syncer.ResolveRedate:             "The imported activity was moved to the bank's new date; nothing new was imported.",
	syncer.ResolveVoidPending:        "The pending activity was deleted from Wealthfolio.",
	syncer.ResolveKeepPending:        "The pending activity stays in Wealthfolio as it is and is no longer tracked.",
}

// gapText says how Wealthfolio's balance differs from the bank's; gap is
// bank minus Wealthfolio.
func gapText(gap, currency string) string {
	d, err := decimal.NewFromString(gap)
	if err != nil {
		return "gap " + gap
	}
	switch d.Sign() {
	case 0:
		return "matches the bank"
	case 1:
		return fmt.Sprintf("Wealthfolio is %s %s lower than the bank", amount(d), currency)
	}
	return fmt.Sprintf("Wealthfolio is %s %s higher than the bank", amount(d.Neg()), currency)
}

// since writes an RFC 3339 time relative to now.
func since(ts string, now time.Time) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ts
	}
	d := now.Sub(t)
	switch days := daysBetween(t.In(now.Location()), now); {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 24*time.Hour && days == 0:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	case days <= 1:
		return "yesterday"
	case days < 7:
		return fmt.Sprintf("%d days ago", days)
	}
	return t.In(now.Location()).Format(time.DateOnly)
}

// setupStep is one item of the dashboard's getting-started checklist.
type setupStep struct {
	Text, Link, Hint string
	Done             bool
}

// setupSteps lists the steps to a first import; nil once all are done.
func setupSteps(apps []db.ListEBAppsRow, sessions []sessionRow, accounts []accountRow) []setupStep {
	appOK := false
	for _, a := range apps {
		if a.ValidatedAt != nil && a.LastError == nil {
			appOK = true
		}
	}
	connected := false
	for _, s := range sessions {
		if s.Status == "AUTHORIZED" {
			connected = true
		}
	}
	mapped, imported := len(accounts) > 0, false
	for _, a := range accounts {
		if a.Mapping == nil {
			mapped = false
			continue
		}
		if a.Mapping.Enabled == 1 {
			imported = true
		}
	}
	for _, a := range accounts {
		if a.Mapping != nil && a.Mapping.Enabled == 1 && a.Mapping.BackfillDoneAt == nil {
			imported = false
		}
	}
	steps := []setupStep{
		{Text: "Add your Enable Banking application", Link: "/setup/app", Done: appOK, Hint: "Already added? Check it on the Settings page."},
		{Text: "Connect a bank", Link: "/connect", Done: connected},
		{Text: "Map each bank account to a Wealthfolio account", Link: "/accounts", Done: mapped},
		{Text: "Import each account's history", Link: "/accounts", Done: imported, Hint: "Preview first import, on each account's card."},
	}
	for _, s := range steps {
		if !s.Done {
			return steps
		}
	}
	return nil
}

// connectError explains a failed bank connection; errors from the bank's or
// Enable Banking's side are summed up, the details being logged.
func connectError(err error) string {
	var cb *connect.CallbackError
	switch {
	case errors.As(err, &cb) && cb.Code == "access_denied":
		return "You cancelled at the bank, or it refused access. Nothing was connected."
	case errors.As(err, &cb):
		why := cb.Description
		if why == "" {
			why = cb.Code
		}
		return "The bank did not authorise access (" + why + "). Nothing was connected."
	case errors.Is(err, connect.ErrInvalidState):
		return "This bank link was already used or has expired. Start again below."
	}
	for _, p := range []string{"start authorisation:", "create session:", "list banks:"} {
		if strings.HasPrefix(err.Error(), p) {
			return "The bank connection failed. Try again; the logs have the details."
		}
	}
	return err.Error()
}
