//go:build sandbox

package enablebanking

import (
	"context"
	"os"
	"testing"
)

func TestSandboxDuplicateReferences(t *testing.T) {
	c := sandboxClient(t)
	uid := os.Getenv("WFEB_EB_SANDBOX_UID")
	if uid == "" {
		t.Skip("WFEB_EB_SANDBOX_UID not set")
	}
	txs, _, err := c.Transactions(context.Background(), uid, TransactionsQuery{DateFrom: "2000-01-01", Strategy: "longest"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	byRef := map[string][]Transaction{}
	empty := 0
	for _, tx := range txs {
		if tx.EntryReference == "" {
			empty++
			continue
		}
		byRef[tx.EntryReference] = append(byRef[tx.EntryReference], tx)
	}
	dupRefs, identical, differing := 0, 0, 0
	shown := 0
	for ref, list := range byRef {
		if len(list) < 2 {
			continue
		}
		dupRefs++
		for _, other := range list[1:] {
			a := list[0]
			if a.TransactionAmount == other.TransactionAmount && a.BookingDate == other.BookingDate &&
				a.CreditDebitIndicator == other.CreditDebitIndicator && a.TransactionID == other.TransactionID {
				identical++
			} else {
				differing++
				if shown < 3 {
					shown++
					t.Logf("ref %s differs: %s %s %s tid=%s | %s %s %s tid=%s", ref,
						a.BookingDate, a.CreditDebitIndicator, a.TransactionAmount.Amount, a.TransactionID,
						other.BookingDate, other.CreditDebitIndicator, other.TransactionAmount.Amount, other.TransactionID)
				}
			}
		}
	}
	t.Logf("%d transactions, %d without entry_reference, %d distinct refs, %d refs repeated, extra copies: %d identical, %d differing",
		len(txs), empty, len(byRef), dupRefs, identical, differing)
}
