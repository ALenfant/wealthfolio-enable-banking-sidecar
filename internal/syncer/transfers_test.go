package syncer

import (
	"fmt"
	"testing"

	"github.com/shopspring/decimal"
)

var transferRule = TransferRule{Keywords: []string{"VIR", "VIREMENT", "TRANSFER"}, WindowDays: 3, Since: "2026-03-01T00:00:00Z"}

// leg builds a new, posted, keyword-matching leg on bank account acct,
// mapped to Wealthfolio account "wf-<acct>" in profile p1.
func leg(id, acct int64, debit bool, date, amount string) TransferLeg {
	return TransferLeg{EntryID: id, BankAccountID: acct, ActivityID: fmt.Sprintf("act-%d", id), Profile: "p1",
		WFAccount: fmt.Sprintf("wf-%d", acct), Currency: "EUR", Date: date, Amount: decimal.RequireFromString(amount),
		Debit: debit, FirstSeenAt: "2026-03-05T06:00:00Z", Description: []string{"VIREMENT EMIS to savings"}}
}

func pairIDs(ps []TransferPair) string {
	s := ""
	for _, p := range ps {
		s += fmt.Sprintf("%d>%d ", p.Out.EntryID, p.In.EntryID)
	}
	return s
}

func TestFindTransferPairs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		legs []TransferLeg
		want string
	}{
		{"same day", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(2, 2, false, "2026-03-05", "40.00")}, "1>2 "},
		{"three days apart", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(2, 2, false, "2026-03-08", "40")}, "1>2 "},
		{"credit first", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(2, 2, false, "2026-03-02", "40")}, "1>2 "},
		{"four days apart", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(2, 2, false, "2026-03-09", "40")}, ""},
		{"other amount", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(2, 2, false, "2026-03-05", "40.01")}, ""},
		{"same direction", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(2, 2, true, "2026-03-05", "40")}, ""},
		{"same bank account", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(2, 1, false, "2026-03-05", "40")}, ""},
		{"other currency", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), func() TransferLeg { l := leg(2, 2, false, "2026-03-05", "40"); l.Currency = "USD"; return l }()}, ""},
		{"same Wealthfolio account", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), func() TransferLeg { l := leg(2, 2, false, "2026-03-05", "40"); l.WFAccount = "wf-1"; return l }()}, ""},
		{"other profile", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), func() TransferLeg { l := leg(2, 2, false, "2026-03-05", "40"); l.Profile = "p2"; return l }()}, ""},
		{"no transfer word", []TransferLeg{
			func() TransferLeg {
				l := leg(1, 1, true, "2026-03-05", "14")
				l.Description = []string{"MONTHLY FEE"}
				return l
			}(),
			func() TransferLeg {
				l := leg(2, 2, false, "2026-03-05", "14")
				l.Description = []string{"FEE REFUND"}
				return l
			}()}, ""},
		{"word inside a longer word", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"),
			func() TransferLeg {
				l := leg(2, 2, false, "2026-03-05", "40")
				l.Description = []string{"VIREMENTS GROUPES", "TRANSFERRED"}
				return l
			}()}, ""},
		{"word glued to digits", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"),
			func() TransferLeg {
				l := leg(2, 2, false, "2026-03-05", "40")
				l.Description = []string{"REF VIR123"}
				return l
			}()}, ""},
		{"word in lower case after punctuation", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"),
			func() TransferLeg {
				l := leg(2, 2, false, "2026-03-05", "40")
				l.Description = []string{"ref/vir:inst"}
				return l
			}()}, "1>2 "},
		{"two possible deposits", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(2, 2, false, "2026-03-05", "40"), leg(3, 3, false, "2026-03-06", "40")}, ""},
		{"two possible withdrawals", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(3, 3, true, "2026-03-05", "40"), leg(2, 2, false, "2026-03-05", "40")}, ""},
		{"pending competitor", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(2, 2, false, "2026-03-05", "40"),
			func() TransferLeg { l := leg(3, 3, false, "2026-03-06", "40"); l.Pending = true; return l }()}, ""},
		{"pending side", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), func() TransferLeg { l := leg(2, 2, false, "2026-03-05", "40"); l.Pending = true; return l }()}, ""},
		{"old competitor", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(2, 2, false, "2026-03-05", "40"),
			func() TransferLeg {
				l := leg(3, 3, false, "2026-03-04", "40")
				l.FirstSeenAt = "2026-02-27T06:00:00Z"
				return l
			}()}, ""},
		{"old leg", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), func() TransferLeg {
			l := leg(2, 2, false, "2026-03-05", "40")
			l.FirstSeenAt = "2026-02-28T06:00:00Z"
			return l
		}()}, ""},
		{"already linked", []TransferLeg{func() TransferLeg { l := leg(1, 1, true, "2026-03-05", "40"); l.Linked = true; return l }(), leg(2, 2, false, "2026-03-05", "40")}, ""},
		{"linked row is no competitor", []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(2, 2, false, "2026-03-05", "40"),
			func() TransferLeg { l := leg(3, 3, false, "2026-03-05", "40"); l.Linked = true; return l }()}, "1>2 "},
		{"several pairs in date order", []TransferLeg{
			leg(5, 1, true, "2026-03-09", "15"), leg(6, 3, false, "2026-03-09", "15"),
			leg(1, 1, true, "2026-03-05", "40"), leg(2, 2, false, "2026-03-05", "40")}, "1>2 5>6 "},
	}
	for _, c := range cases {
		if got := pairIDs(FindTransferPairs(c.legs, transferRule)); got != c.want {
			t.Errorf("%s: pairs %q, want %q", c.name, got, c.want)
		}
	}
}

// Without a start (the read-only check), legs of any age pair.
func TestFindTransferPairsWithoutSince(t *testing.T) {
	t.Parallel()
	old := leg(1, 1, true, "2026-01-05", "40")
	old.FirstSeenAt = "2026-01-06T06:00:00Z"
	r := transferRule
	r.Since = ""
	if got := pairIDs(FindTransferPairs([]TransferLeg{old, leg(2, 2, false, "2026-01-05", "40")}, r)); got != "1>2 " {
		t.Fatalf("pairs %q", got)
	}
}

func TestTransferLegFromCandidate(t *testing.T) {
	t.Parallel()
	desc, err := recordDescription(`{"remittance":["VIREMENT EMIS","to savings"],"amount":"40"}`)
	if err != nil || len(desc) != 2 || desc[1] != "to savings" {
		t.Fatalf("description %v, %v", desc, err)
	}
}

// Legs dated before From still compete but are never converted, so a pair at
// the edge of the read window is not mistaken for unique.
func TestFindTransferPairsFrom(t *testing.T) {
	t.Parallel()
	r := transferRule
	r.From = "2026-03-05"
	edge := []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(2, 2, false, "2026-03-05", "40")}
	if got := pairIDs(FindTransferPairs(edge, r)); got != "1>2 " {
		t.Fatalf("pair on the edge: %q", got)
	}
	if got := pairIDs(FindTransferPairs(append(edge, leg(3, 3, false, "2026-03-03", "40")), r)); got != "" {
		t.Fatalf("competitor before From ignored: %q", got)
	}
	old := []TransferLeg{leg(1, 1, true, "2026-03-04", "40"), leg(2, 2, false, "2026-03-05", "40")}
	if got := pairIDs(FindTransferPairs(old, r)); got != "" {
		t.Fatalf("leg before From converted: %q", got)
	}
}

// A leg without a stored description (a rebuilt entry) may be a transfer: it
// blocks other pairs but is never converted.
func TestLegWithoutDescriptionOnlyCompetes(t *testing.T) {
	t.Parallel()
	bare := func(l TransferLeg) TransferLeg { l.Description = nil; return l }
	if got := pairIDs(FindTransferPairs([]TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(2, 2, false, "2026-03-05", "40"),
		bare(leg(3, 3, false, "2026-03-05", "40"))}, transferRule)); got != "" {
		t.Fatalf("competitor without description ignored: %q", got)
	}
	if got := pairIDs(FindTransferPairs([]TransferLeg{leg(1, 1, true, "2026-03-05", "40"), bare(leg(2, 2, false, "2026-03-05", "40"))}, transferRule)); got != "" {
		t.Fatalf("leg without description converted: %q", got)
	}
}

// A pair converts only once every account of its profile was read past
// both sides plus the window: a competitor may be dated that much later.
func TestPairWaitsForEveryAccountToBeRead(t *testing.T) {
	t.Parallel()
	r := transferRule
	pair := []TransferLeg{leg(1, 1, true, "2026-03-05", "40"), leg(2, 2, false, "2026-03-06", "40")}
	for _, to := range []string{"2026-03-05", "2026-03-06", "2026-03-08"} {
		r.ReadTo = map[string]string{"p1": to}
		if got := pairIDs(FindTransferPairs(pair, r)); got != "" {
			t.Fatalf("converted with every account read to %s only: %q", to, got)
		}
	}
	r.ReadTo = map[string]string{"p1": "2026-03-09"}
	if got := pairIDs(FindTransferPairs(pair, r)); got != "1>2 " {
		t.Fatalf("pairs %q", got)
	}
	r.ReadTo = map[string]string{}
	if got := pairIDs(FindTransferPairs(pair, r)); got != "" {
		t.Fatalf("converted with no read recorded for the profile: %q", got)
	}
}
