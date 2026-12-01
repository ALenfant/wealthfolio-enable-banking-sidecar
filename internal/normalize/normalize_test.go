package normalize

import (
	"fmt"
	"strings"
	"testing"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
)

const acct = "hashA|EUR"

func opts() Options { return Options{AccountKey: acct, IncludePending: true} }

func TestBookedWithEntryReference(t *testing.T) {
	recs, skipped := Normalize([]eb.Transaction{{
		EntryReference:        "ER-1",
		TransactionAmount:     eb.Amount{Currency: "eur", Amount: "-25.990"},
		Creditor:              &eb.Party{Name: "  Grocery   Store "},
		Debtor:                &eb.Party{Name: "Me"},
		CreditorAccount:       &eb.AccountIdentification{IBAN: "fr76 3000 6000 0112 3456 7890 189"},
		CreditDebitIndicator:  "DBIT",
		Status:                "BOOK",
		BookingDate:           "2026-03-02",
		ValueDate:             "2026-03-01",
		RemittanceInformation: []string{"SVWZ+Groceries  purchase", "EREF+inv-42", "  "},
	}}, opts())
	if len(skipped) != 0 || len(recs) != 1 {
		t.Fatalf("recs=%v skipped=%v", recs, skipped)
	}
	r := recs[0]
	if r.ID != "r:ER-1:2026-03-02" || r.Derived || r.EntryReference != "ER-1" {
		t.Errorf("id = %q derived=%v", r.ID, r.Derived)
	}
	if r.Direction != Debit || r.Amount.String() != "25.99" || r.Currency != "EUR" || r.Date != "2026-03-02" {
		t.Errorf("economics = %s %s %s %s", r.Direction, r.Amount, r.Currency, r.Date)
	}
	// Counterparty of a debit is the creditor, not us.
	if r.Counterparty != "Grocery Store" || r.CounterpartyIBAN != "FR7630006000011234567890189" || r.CounterpartyNorm != "grocery store" {
		t.Errorf("counterparty = %q %q %q", r.Counterparty, r.CounterpartyIBAN, r.CounterpartyNorm)
	}
	if strings.Join(r.Remittance, "|") != "Groceries purchase|inv-42" {
		t.Errorf("remittance = %q", r.Remittance)
	}
	if got := Notes(r); got != "Grocery Store · Groceries purchase inv-42 [eb:r:ER-1:2026-03-02]" {
		t.Errorf("notes = %q", got)
	}
}

func TestCreditCounterpartyIsDebtor(t *testing.T) {
	recs, _ := Normalize([]eb.Transaction{{
		EntryReference: "ER-2", TransactionAmount: eb.Amount{Currency: "EUR", Amount: "100.50"},
		Creditor: &eb.Party{Name: "Me"}, Debtor: &eb.Party{Name: "Employer Inc"},
		CreditDebitIndicator: "CRDT", Status: "BOOK", BookingDate: "2026-03-01",
	}}, opts())
	if recs[0].Counterparty != "Employer Inc" || recs[0].Direction != Credit {
		t.Fatalf("%+v", recs[0])
	}
}

func TestDirectionFromSignWhenIndicatorMissing(t *testing.T) {
	// A negative amount is an explicit debit; a positive one without an
	// indicator could be either (banks often send absolute amounts): skipped.
	recs, skipped := Normalize([]eb.Transaction{
		{EntryReference: "a", TransactionAmount: eb.Amount{Currency: "EUR", Amount: "-3"}, Status: "BOOK", BookingDate: "2026-03-01"},
		{EntryReference: "b", TransactionAmount: eb.Amount{Currency: "EUR", Amount: "3"}, Status: "BOOK", BookingDate: "2026-03-01"},
	}, opts())
	if len(recs) != 1 || recs[0].Direction != Debit {
		t.Fatalf("records %+v", recs)
	}
	if len(skipped) != 1 || skipped[0].Reason != SkipNoDirection || skipped[0].Index != 1 {
		t.Fatalf("skipped %+v", skipped)
	}
}

func TestSkips(t *testing.T) {
	txs := []eb.Transaction{
		{EntryReference: "z", TransactionAmount: eb.Amount{Currency: "EUR", Amount: "0.00"}, CreditDebitIndicator: "DBIT", Status: "BOOK", BookingDate: "2026-03-01"},
		{EntryReference: "x", TransactionAmount: eb.Amount{Currency: "EUR", Amount: "1,5"}, CreditDebitIndicator: "DBIT", Status: "BOOK", BookingDate: "2026-03-01"},
		{EntryReference: "n", TransactionAmount: eb.Amount{Currency: "EUR", Amount: "1"}, CreditDebitIndicator: "DBIT", Status: "BOOK"},
		{EntryReference: "h", TransactionAmount: eb.Amount{Currency: "EUR", Amount: "1"}, CreditDebitIndicator: "DBIT", Status: "HOLD", BookingDate: "2026-03-01"},
		{EntryReference: "p", TransactionAmount: eb.Amount{Currency: "EUR", Amount: "1"}, CreditDebitIndicator: "DBIT", Status: "PDNG", TransactionDate: "2026-03-01"},
		{EntryReference: "u", TransactionAmount: eb.Amount{Currency: "USD", Amount: "1"}, CreditDebitIndicator: "DBIT", Status: "BOOK", BookingDate: "2026-03-01"},
	}
	recs, skipped := Normalize(txs, Options{AccountKey: acct, Currency: "EUR"}) // pending off
	if len(recs) != 0 {
		t.Fatalf("recs = %+v", recs)
	}
	want := []string{SkipZeroAmount, SkipBadAmount, SkipNoDate, SkipStatus, SkipStatus, SkipOtherCurrency}
	for i, s := range skipped {
		if s.Reason != want[i] || s.Index != i {
			t.Errorf("skip %d = %+v, want %s", i, s, want[i])
		}
	}
}

func TestPendingDatePreference(t *testing.T) {
	recs, _ := Normalize([]eb.Transaction{{
		TransactionAmount: eb.Amount{Currency: "EUR", Amount: "-10"}, CreditDebitIndicator: "DBIT", Status: "PDNG",
		TransactionDate: "2026-03-03", ValueDate: "2026-03-05",
	}}, opts())
	if recs[0].Date != "2026-03-03" {
		t.Fatalf("pending date = %s", recs[0].Date)
	}
}

// A pending transaction without entry_reference keeps its derived ID when it
// becomes booked (booking date added, status changed).
func TestDerivedIDStablePendingToBooked(t *testing.T) {
	base := eb.Transaction{
		TransactionAmount: eb.Amount{Currency: "EUR", Amount: "-12.00"}, CreditDebitIndicator: "DBIT",
		Creditor: &eb.Party{Name: "Cafe"}, TransactionDate: "2026-03-03", RemittanceInformation: []string{"CARD 1234"},
	}
	pending, booked := base, base
	pending.Status = "PDNG"
	booked.Status, booked.BookingDate, booked.ValueDate = "BOOK", "2026-03-05", "2026-03-05"
	p, _ := Normalize([]eb.Transaction{pending}, opts())
	b, _ := Normalize([]eb.Transaction{booked}, opts())
	if !p[0].Derived || p[0].ID != b[0].ID {
		t.Fatalf("pending id %q != booked id %q", p[0].ID, b[0].ID)
	}
	// Scoped by account.
	other, _ := Normalize([]eb.Transaction{booked}, Options{AccountKey: "hashB|EUR", IncludePending: true})
	if other[0].ID == b[0].ID {
		t.Fatal("derived ids must differ across accounts")
	}
	// Amount change → new id (documented limitation, handled by pairing).
	changed := pending
	changed.TransactionAmount.Amount = "-15.00"
	c, _ := Normalize([]eb.Transaction{changed}, opts())
	if c[0].ID == p[0].ID {
		t.Fatal("amount change should change the derived id")
	}
}

func TestDerivedOccurrenceSuffixBookedFirst(t *testing.T) {
	tx := func(status string) eb.Transaction {
		return eb.Transaction{TransactionAmount: eb.Amount{Currency: "EUR", Amount: "-1"}, CreditDebitIndicator: "DBIT",
			Status: status, TransactionDate: "2026-03-03", BookingDate: "2026-03-03"}
	}
	// Bank order is kept; numbering goes booked first, then pending.
	recs, _ := Normalize([]eb.Transaction{tx("PDNG"), tx("BOOK"), tx("BOOK")}, opts())
	base := recs[1].ID
	if !strings.HasPrefix(base, "d:") || len(base) != len("d:")+32 {
		t.Fatalf("first booked should carry the unsuffixed base id, got %s", base)
	}
	if recs[2].ID != base+"-2" || recs[0].ID != base+"-3" {
		t.Fatalf("ids = %s, %s, %s", recs[0].ID, recs[1].ID, recs[2].ID)
	}
}

func TestSourceRecordIDAndFingerprint(t *testing.T) {
	id := SourceRecordID(AccountKey("hashA", "eur"), "ER-1")
	if !strings.HasPrefix(id, "eb:") || !strings.HasSuffix(id, ":ER-1") || len(id) != len("eb:")+12+len(":ER-1") {
		t.Fatalf("source record id = %q", id)
	}
	if SourceRecordID(AccountKey("hashA", "EUR"), "ER-1") != id {
		t.Fatal("currency must be case-insensitive in the account key")
	}
	recs, _ := Normalize([]eb.Transaction{
		{EntryReference: "a", TransactionAmount: eb.Amount{Currency: "EUR", Amount: "-1.50"}, CreditDebitIndicator: "DBIT", Status: "BOOK", BookingDate: "2026-03-01"},
		{EntryReference: "b", TransactionAmount: eb.Amount{Currency: "EUR", Amount: "-1.5"}, CreditDebitIndicator: "DBIT", Status: "BOOK", BookingDate: "2026-03-01"},
	}, opts())
	if recs[0].Fingerprint != recs[1].Fingerprint {
		t.Fatal("fingerprint must not depend on decimal formatting")
	}
}

func TestNotesTruncationAndEmpty(t *testing.T) {
	r := Record{ID: "d:0123456789abcdef0123", Remittance: []string{strings.Repeat("é", 600)}}
	n := Notes(r)
	if !strings.HasSuffix(n, "… [eb:d:0123456789abcdef0123]") || len([]rune(n)) > 540 {
		t.Fatalf("notes = %q (len %d)", n[len(n)-30:], len([]rune(n)))
	}
	if Notes(Record{ID: "X"}) != "[eb:X]" {
		t.Fatal("empty notes")
	}
}

// Banks reuse entry_reference for different transactions (standing orders):
// every occurrence must survive with a stable, response-independent ID.
func TestReusedEntryReference(t *testing.T) {
	order := func(date string) eb.Transaction {
		return eb.Transaction{EntryReference: "3342223455", TransactionAmount: eb.Amount{Currency: "DKK", Amount: "1500.0"},
			CreditDebitIndicator: "DBIT", Status: "BOOK", BookingDate: date}
	}
	all, _ := Normalize([]eb.Transaction{order("2021-08-31"), order("2021-07-30"), order("2021-06-30")}, opts())
	if len(all) != 3 || all[0].ID == all[1].ID || all[1].ID == all[2].ID {
		t.Fatalf("ids = %v", []string{all[0].ID, all[1].ID, all[2].ID})
	}
	// Same transaction alone in a smaller window → same ID as in the full history.
	one, _ := Normalize([]eb.Transaction{order("2021-07-30")}, opts())
	if one[0].ID != all[1].ID {
		t.Fatalf("id depends on the response: %s vs %s", one[0].ID, all[1].ID)
	}
	// Same reference twice on the same day → occurrence suffix.
	twice, _ := Normalize([]eb.Transaction{order("2021-08-31"), order("2021-08-31")}, opts())
	if twice[1].ID != twice[0].ID+"-2" {
		t.Fatalf("same-day ids = %s, %s", twice[0].ID, twice[1].ID)
	}
}

func TestNotesSkipRemittanceRepeatingCounterparty(t *testing.T) {
	r := Record{ID: "X", Counterparty: "skat.dk 88613", CounterpartyNorm: "skat.dk 88613", Remittance: []string{"SKAT.DK  88613"}}
	if got := Notes(r); got != "skat.dk 88613 [eb:X]" {
		t.Fatalf("notes = %q", got)
	}
}

// Rows with neither a counterparty name nor remittance text fall back to the
// bank's transaction-code description, then its note, then the masked IBAN of
// the other side. These fields never change the ID or the fingerprint.
func TestNotesFallback(t *testing.T) {
	bare := func(mod func(*eb.Transaction)) eb.Transaction {
		tx := eb.Transaction{TransactionAmount: eb.Amount{Currency: "EUR", Amount: "12.50"},
			CreditDebitIndicator: "DBIT", Status: "BOOK", BookingDate: "2026-03-02"}
		if mod != nil {
			mod(&tx)
		}
		return tx
	}
	one := func(tx eb.Transaction) Record {
		t.Helper()
		recs, skipped := Normalize([]eb.Transaction{tx}, opts())
		if len(recs) != 1 || len(skipped) != 0 {
			t.Fatalf("recs=%v skipped=%v", recs, skipped)
		}
		return recs[0]
	}
	plain := one(bare(nil))
	cases := []struct {
		name, want string
		mod        func(*eb.Transaction)
	}{
		{"description", "Card payment", func(tx *eb.Transaction) {
			tx.BankTransactionCode = &eb.BankTransactionCode{Description: " Card  payment ", Code: "PMNT"}
			tx.Note = "ignored when a description exists"
		}},
		{"note", "ATM withdrawal", func(tx *eb.Transaction) { tx.Note = "ATM withdrawal" }},
		{"debit IBAN", "To account …0189", func(tx *eb.Transaction) {
			tx.CreditorAccount = &eb.AccountIdentification{IBAN: "FR76 3000 6000 0112 3456 7890 189"}
		}},
		{"credit IBAN", "From account …0189", func(tx *eb.Transaction) {
			tx.CreditDebitIndicator = "CRDT"
			tx.DebtorAccount = &eb.AccountIdentification{IBAN: "FR7630006000011234567890189"}
		}},
	}
	for _, c := range cases {
		r := one(bare(c.mod))
		if got := Notes(r); got != c.want+" [eb:"+r.ID+"]" {
			t.Errorf("%s: notes = %q", c.name, got)
		}
		if c.name == "description" || c.name == "note" {
			if r.ID != plain.ID || r.Fingerprint != plain.Fingerprint {
				t.Errorf("%s: id/fingerprint changed: %s/%s vs %s/%s", c.name, r.ID, r.Fingerprint, plain.ID, plain.Fingerprint)
			}
		}
	}
	// A name or remittance text wins over every fallback.
	named := one(bare(func(tx *eb.Transaction) {
		tx.Creditor = &eb.Party{Name: "Shop"}
		tx.Note = "a note"
		tx.BankTransactionCode = &eb.BankTransactionCode{Description: "Card payment"}
	}))
	if got := Notes(named); got != "Shop [eb:"+named.ID+"]" {
		t.Errorf("named: notes = %q", got)
	}
}

func TestPositionalReference(t *testing.T) {
	for ref, want := range map[string]bool{
		"2026-11-24T00:00:00-0": true, "2026-11-24T00:00:00-12": true, "2026-11-24-3": true, "2026-11-24.0": true,
		"2026-11-24": true, "REF-2": false, "20261124-1": false, "2026-11-24T10:15:00": false,
		"2026-11-24T10:15:00-1": false, "ER-2026-11-24.1": false, "123456789012345-2026-11-25-03.04.13.1234": false,
	} {
		if got := PositionalReference(ref); got != want {
			t.Errorf("%q: %v, want %v", ref, got, want)
		}
	}
}

// posTx is a booked row whose reference is its booking date and position.
func posTx(pos int, date, amount, dir, text string) eb.Transaction {
	return eb.Transaction{EntryReference: fmt.Sprintf("%sT00:00:00-%d", date, pos), TransactionAmount: eb.Amount{Currency: "EUR", Amount: amount},
		CreditDebitIndicator: dir, Status: "BOOK", BookingDate: date, RemittanceInformation: []string{text}}
}

// A reference made of the booking date and the row's position is not an
// identity: the id is derived from the row itself, so renumbering the day
// leaves every id as it was. The reference is kept for display.
func TestPositionalReferenceIsNotIdentity(t *testing.T) {
	before, _ := Normalize([]eb.Transaction{posTx(0, "2026-11-24", "-40", "DBIT", "invoice"), posTx(1, "2026-11-24", "5", "CRDT", "refill")}, opts())
	after, _ := Normalize([]eb.Transaction{posTx(0, "2026-11-24", "7", "CRDT", "late card"), posTx(1, "2026-11-24", "-40", "DBIT", "invoice"),
		posTx(2, "2026-11-24", "5", "CRDT", "refill")}, opts())
	if !strings.HasPrefix(before[0].ID, "d:") || !before[0].Derived || before[0].EntryReference != "2026-11-24T00:00:00-0" {
		t.Fatalf("record %+v", before[0])
	}
	if after[1].ID != before[0].ID || after[2].ID != before[1].ID {
		t.Fatalf("ids moved with the positions: %s %s → %s %s", before[0].ID, before[1].ID, after[1].ID, after[2].ID)
	}
	// Moved to another day, the row gets another id.
	moved, _ := Normalize([]eb.Transaction{posTx(0, "2026-11-25", "-40", "DBIT", "invoice")}, opts())
	if moved[0].ID == before[0].ID {
		t.Fatal("re-dated row kept its id")
	}
	// Identical rows on one day are numbered, booked first.
	twice, _ := Normalize([]eb.Transaction{posTx(0, "2026-11-24", "-3", "DBIT", "coffee"), posTx(1, "2026-11-24", "-3", "DBIT", "coffee")}, opts())
	if twice[1].ID != twice[0].ID+"-2" {
		t.Fatalf("identical rows: %s, %s", twice[0].ID, twice[1].ID)
	}
}
