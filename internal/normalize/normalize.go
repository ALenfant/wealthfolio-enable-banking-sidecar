// Package normalize turns Enable Banking transactions into Records with a
// stable identity, exact amounts and Wealthfolio-ready fields (DESIGN.md §7).
package normalize

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
)

// Directions.
const (
	Credit = "CRDT" // money in
	Debit  = "DBIT" // money out
)

// Record is a normalised bank transaction.
type Record struct {
	ID               string          `json:"id"`      // "r:<entry_reference>:<date>" or derived "d:…" (§7.1)
	Derived          bool            `json:"derived"` // ID derived from content (no entry_reference)
	EntryReference   string          `json:"entry_reference,omitempty"`
	Status           string          `json:"status"` // BOOK, PDNG, …
	Direction        string          `json:"direction"`
	Amount           decimal.Decimal `json:"amount"` // absolute value
	Currency         string          `json:"currency"`
	Date             string          `json:"date"` // YYYY-MM-DD
	BookingDate      string          `json:"booking_date,omitempty"`
	Counterparty     string          `json:"counterparty,omitempty"`
	CounterpartyIBAN string          `json:"counterparty_iban,omitempty"`
	CounterpartyNorm string          `json:"counterparty_norm,omitempty"`
	Remittance       []string        `json:"remittance,omitempty"`
	BankTxCode       string          `json:"bank_tx_code,omitempty"`
	MCC              string          `json:"mcc,omitempty"`
	// Display-only fallbacks for the notes, never part of the ID or fingerprint.
	BankTxDescription string `json:"bank_tx_description,omitempty"`
	BankNote          string `json:"bank_note,omitempty"`
	Fingerprint       string `json:"fingerprint"` // economics: date|amount|currency|direction
	// Rebuilt marks a record recovered from a Wealthfolio activity: its
	// description and references are unknown.
	Rebuilt bool `json:"rebuilt,omitempty"`
}

// Booked reports whether the record is booked.
func (r Record) Booked() bool { return r.Status == enablebanking.StatusBooked }

// Skip reasons for transactions that are not turned into records.
const (
	SkipZeroAmount    = "zero_amount"
	SkipBadAmount     = "invalid_amount"
	SkipNoDate        = "no_date"
	SkipStatus        = "unsupported_status"
	SkipOtherCurrency = "other_currency"
	SkipNoDirection   = "no_direction" // no credit/debit indicator and a positive amount
)

// Skipped describes a transaction that was not normalised.
type Skipped struct {
	Reason string
	Index  int // position in the bank response
}

// Options control normalisation for one bank account.
type Options struct {
	// AccountKey identifies the bank account (identification_hash + currency);
	// it scopes derived IDs.
	AccountKey string
	// Currency, when set, keeps only transactions in that currency (accounts
	// reported as XXX, DESIGN.md §6.5). Others are skipped as SkipOtherCurrency.
	Currency string
	// IncludePending keeps PDNG transactions.
	IncludePending bool
}

var dateRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// Normalize converts a bank response into records, in bank order, skipping
// what cannot be imported. Derived IDs get occurrence suffixes for identical
// transactions, booked ones numbered before pending ones (§7.1).
func Normalize(txs []enablebanking.Transaction, opts Options) ([]Record, []Skipped) {
	type cand struct {
		rec  Record
		base string
		idx  int
	}
	var cands []cand
	var skipped []Skipped
	for i, t := range txs {
		switch t.Status {
		case enablebanking.StatusBooked:
		case enablebanking.StatusPending:
			if !opts.IncludePending {
				skipped = append(skipped, Skipped{SkipStatus, i})
				continue
			}
		default:
			skipped = append(skipped, Skipped{SkipStatus, i})
			continue
		}
		amt, err := parseAmount(t.TransactionAmount.Amount)
		if err != nil {
			skipped = append(skipped, Skipped{SkipBadAmount, i})
			continue
		}
		if amt.IsZero() {
			skipped = append(skipped, Skipped{SkipZeroAmount, i})
			continue
		}
		cur := strings.ToUpper(strings.TrimSpace(t.TransactionAmount.Currency))
		if opts.Currency != "" && cur != opts.Currency {
			skipped = append(skipped, Skipped{SkipOtherCurrency, i})
			continue
		}
		dir := t.CreditDebitIndicator
		if dir != Credit && dir != Debit {
			// Without an indicator only a negative amount is unambiguous:
			// banks often send absolute amounts, so a positive one could be
			// money out. Guessing would turn withdrawals into deposits.
			if !amt.IsNegative() {
				skipped = append(skipped, Skipped{SkipNoDirection, i})
				continue
			}
			dir = Debit
		}
		date := pickDate(t)
		if date == "" {
			skipped = append(skipped, Skipped{SkipNoDate, i})
			continue
		}
		r := Record{
			Status: t.Status, Direction: dir, Amount: amt.Abs(), Currency: cur, Date: date,
			BookingDate: validDate(t.BookingDate), MCC: t.MerchantCategoryCode,
		}
		// The counterparty is the other side: debtor pays us, creditor is paid.
		if dir == Credit {
			r.Counterparty, r.CounterpartyIBAN = partyName(t.Debtor), iban(t.DebtorAccount)
		} else {
			r.Counterparty, r.CounterpartyIBAN = partyName(t.Creditor), iban(t.CreditorAccount)
		}
		r.CounterpartyNorm = normText(r.Counterparty)
		r.Remittance = cleanRemittance(t.RemittanceInformation)
		if t.BankTransactionCode != nil {
			r.BankTxCode = strings.Trim(strings.Join([]string{t.BankTransactionCode.Code, t.BankTransactionCode.SubCode}, "/"), "/")
			r.BankTxDescription = strings.Join(strings.Fields(t.BankTransactionCode.Description), " ")
		}
		r.BankNote = strings.Join(strings.Fields(t.Note), " ")
		r.Fingerprint = fingerprint(r)

		c := cand{rec: r, idx: i}
		ref := strings.TrimSpace(t.EntryReference)
		if ref != "" && PositionalReference(ref) {
			// A day and a position in it: renumbered when the bank inserts,
			// removes or moves a row, so the id is derived from the row instead.
			c.rec.EntryReference = ref
			c.base = derivedBase(opts.AccountKey, t, r)
			c.rec.Derived = true
		} else if ref != "" {
			// Banks reuse entry_reference across different transactions (e.g. a
			// monthly standing order), so the reference is combined with the
			// booking date (the record date for pending rows). This never
			// depends on the rest of the response, so IDs are stable across runs.
			c.rec.EntryReference = ref
			c.base = "r:" + ref + ":" + firstNonEmpty(r.BookingDate, r.Date)
		} else {
			c.base = derivedBase(opts.AccountKey, t, r)
			c.rec.Derived = true
		}
		cands = append(cands, c)
	}

	// Occurrence counters for identical bases (same reference on the same day,
	// identical derived content): booked first, then pending, each in bank order.
	counts := map[string]int{}
	for _, booked := range []bool{true, false} {
		for i := range cands {
			c := &cands[i]
			if c.rec.Booked() != booked {
				continue
			}
			counts[c.base]++
			c.rec.ID = c.base
			if n := counts[c.base]; n > 1 {
				c.rec.ID = fmt.Sprintf("%s-%d", c.base, n)
			}
		}
	}
	out := make([]Record, len(cands))
	for i, c := range cands {
		out[i] = c.rec
	}
	return out, skipped
}

func parseAmount(s string) (decimal.Decimal, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return decimal.Decimal{}, fmt.Errorf("empty amount")
	}
	return decimal.NewFromString(s)
}

// pickDate: booked rows prefer the booking date, pending rows the transaction date.
func pickDate(t enablebanking.Transaction) string {
	order := []string{t.BookingDate, t.ValueDate, t.TransactionDate}
	if t.Status != enablebanking.StatusBooked {
		order = []string{t.TransactionDate, t.ValueDate, t.BookingDate}
	}
	for _, d := range order {
		if v := validDate(d); v != "" {
			return v
		}
	}
	return ""
}

func validDate(d string) string {
	d = strings.TrimSpace(d)
	if len(d) > 10 {
		d = d[:10] // tolerate date-times
	}
	if !dateRE.MatchString(d) {
		return ""
	}
	if _, err := time.Parse(time.DateOnly, d); err != nil {
		return ""
	}
	return d
}

func partyName(p *enablebanking.Party) string {
	if p == nil {
		return ""
	}
	return strings.Join(strings.Fields(p.Name), " ")
}

func iban(a *enablebanking.AccountIdentification) string {
	if a == nil {
		return ""
	}
	return strings.ToUpper(strings.ReplaceAll(a.IBAN, " ", ""))
}

func normText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// positionalRefRE matches references made of a date and, optionally, the
// row's position in that day: "2026-11-24T00:00:00-0", "2026-11-24-3",
// "2026-11-24.0" or "2026-11-24".
var positionalRefRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(?:T00:00:00-\d+|[-.]\d+)?$`)

// PositionalReference reports whether an entry_reference only says which
// day a row is on and where in the day, so it is not the row's identity.
func PositionalReference(ref string) bool { return positionalRefRE.MatchString(ref) }

// TextKey is the description of a record for comparing two rows: its
// remittance lines and counterparty, normalised.
func TextKey(r Record) string {
	return normText(strings.Join(r.Remittance, " ")) + "\x1f" + r.CounterpartyNorm
}

// HasText reports whether a record has any description.
func HasText(r Record) bool { return TextKey(r) != "\x1f" }

// SEPA / ISO 20022 structured remittance prefixes, stripped from the start of
// each line (allowlist, as in Actual Budget's provider).
var sepaPrefixRE = regexp.MustCompile(`^(?:EREF|KREF|MREF|CRED|DBTR|CDTR|SVWZ|SVCL|PURP|RTRN|REJT|REFE|SDVA|INDA|NTAV|ULTC|ULTD|ULTB|ABWA|ABWE|IBAN|BIC|COAM|OAMT|REMI|SQTP|ROC)\+`)

func cleanRemittance(lines []string) []string {
	var out []string
	for _, l := range lines {
		l = strings.Join(strings.Fields(sepaPrefixRE.ReplaceAllString(strings.TrimSpace(l), "")), " ")
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func fingerprint(r Record) string {
	h := sha256.Sum256([]byte(strings.Join([]string{r.Date, r.Amount.String(), r.Currency, r.Direction}, "|")))
	return hex.EncodeToString(h[:16])
}

// derivedBase hashes the fields that normally survive pending→booked: status
// is excluded and the booking date is only used as a last resort (§7.1).
func derivedBase(accountKey string, t enablebanking.Transaction, r Record) string {
	date := firstNonEmpty(validDate(t.TransactionDate), validDate(t.ValueDate), validDate(t.BookingDate))
	parts, _ := json.Marshal([]any{
		accountKey, date, r.Amount.String(), r.Currency, r.Direction,
		r.CounterpartyNorm, r.CounterpartyIBAN, strings.Join(r.Remittance, "\n"), strings.TrimSpace(t.ReferenceNumber),
	})
	h := sha256.Sum256(parts)
	return "d:" + hex.EncodeToString(h[:16])
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// AccountKey returns the bank-account key used to scope IDs: the
// identification hash plus the (chosen) currency (§5.1).
func AccountKey(identificationHash, currency string) string {
	return identificationHash + "|" + strings.ToUpper(currency)
}

// ShortAccount returns a short, stable, opaque label for a bank account,
// used inside Wealthfolio source record IDs.
func ShortAccount(accountKey string) string {
	h := sha256.Sum256([]byte(accountKey))
	return hex.EncodeToString(h[:6])
}

// SourceRecordID is the Wealthfolio sourceRecordId of a record (§7.1).
func SourceRecordID(accountKey, recordID string) string {
	return "eb:" + ShortAccount(accountKey) + ":" + recordID
}

// Notes builds the Wealthfolio notes: counterparty · remittance [eb:<short id>],
// falling back to the bank's description, note or the other side's masked IBAN.
func Notes(r Record) string {
	var parts []string
	if r.Counterparty != "" {
		parts = append(parts, r.Counterparty)
	}
	if len(r.Remittance) > 0 {
		// Skip remittance text that only repeats the counterparty.
		if rem := strings.Join(r.Remittance, " "); normText(rem) != r.CounterpartyNorm {
			parts = append(parts, rem)
		}
	}
	if len(parts) == 0 {
		// Nothing describes the row: use what the bank adds for display.
		switch {
		case r.BankTxDescription != "":
			parts = append(parts, r.BankTxDescription)
		case r.BankNote != "":
			parts = append(parts, r.BankNote)
		case len(r.CounterpartyIBAN) >= 4:
			dir := "To"
			if r.Direction == Credit {
				dir = "From"
			}
			parts = append(parts, dir+" account …"+r.CounterpartyIBAN[len(r.CounterpartyIBAN)-4:])
		}
	}
	text := strings.Join(parts, " · ")
	const maxText = 480
	if runes := []rune(text); len(runes) > maxText {
		text = string(runes[:maxText]) + "…"
	}
	short := r.ID
	if len(short) > 48 {
		short = short[:48]
	}
	tag := "[eb:" + short + "]"
	if text == "" {
		return tag
	}
	return text + " " + tag
}
