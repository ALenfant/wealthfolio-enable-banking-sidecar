package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// transfers prints the pairs the transfer rule finds among every imported
// transaction, whatever their age. It only reads the database.
func transfers(ctx context.Context, environ []string, stdout, stderr io.Writer) int {
	cfg, err := config.Load(environ)
	if err != nil {
		fmt.Fprintf(stderr, "configuration invalid:\n%v\n", err)
		return exitConfig
	}
	st, err := store.OpenReadOnly(ctx, cfg.DataDir)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(stdout, "No transfers found.")
		return exitOK
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	defer st.Close()
	rows, err := st.Q.ListSettings(ctx)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	stored := map[string]json.RawMessage{}
	for _, r := range rows {
		stored[r.Key] = json.RawMessage(r.Value)
	}
	delete(stored, "transfers.since")
	s, _, _ := config.Effective(stored, cfg)

	cands, err := st.Q.ListTransferCandidates(ctx, "")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	var legs []syncer.TransferLeg
	for _, r := range cands {
		amt, err := decimal.NewFromString(r.Amount)
		if err != nil {
			continue
		}
		var rec struct {
			Remittance []string `json:"remittance"`
		}
		_ = json.Unmarshal([]byte(r.RecordJson), &rec)
		profile := ""
		if r.WfProfileID != nil {
			profile = *r.WfProfileID
		}
		legs = append(legs, syncer.TransferLeg{EntryID: r.ID, BankAccountID: r.BankAccountID, Profile: profile,
			WFAccount: r.WfAccountID, Currency: r.Currency, Date: r.TxDate, Amount: amt, Debit: r.Direction == normalize.Debit,
			Pending: r.Status == wf.StatusPending, Linked: r.TransferLinkedAt != nil, Description: rec.Remittance})
	}
	pairs := syncer.FindTransferPairs(legs, syncer.TransferRule{Keywords: s.TransferKeywords, WindowDays: s.TransferWindowDays})
	if len(pairs) == 0 {
		fmt.Fprintln(stdout, "No transfers found.")
		return exitOK
	}
	names := map[int64]string{}
	name := func(id int64) string {
		if n, ok := names[id]; ok {
			return n
		}
		n := fmt.Sprintf("account %d", id)
		if a, err := st.Q.GetBankAccount(ctx, id); err == nil && a.DisplayName != nil && *a.DisplayName != "" {
			n = *a.DisplayName
		}
		names[id] = n
		return n
	}
	for _, p := range pairs {
		fmt.Fprintf(stdout, "%s  %s → %s  %s %s\n", p.Out.Date, name(p.Out.BankAccountID), name(p.In.BankAccountID), p.Out.Amount, p.Out.Currency)
	}
	word := "transfers"
	if len(pairs) == 1 {
		word = "transfer"
	}
	fmt.Fprintf(stdout, "%d %s found with the transfer words %v and %d days at most between the two sides.\n",
		len(pairs), word, s.TransferKeywords, s.TransferWindowDays)
	return exitOK
}
