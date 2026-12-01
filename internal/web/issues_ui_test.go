package web

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
)

func TestEveryResolutionHasAMessage(t *testing.T) {
	for _, a := range []string{syncer.ResolveSkip, syncer.ResolveCreate, syncer.ResolveMatch, syncer.ResolveAccept,
		syncer.ResolveKeep, syncer.ResolveSame, syncer.ResolveVoidPending, syncer.ResolveKeepPending, syncer.ResolveRedate} {
		if resolvedTexts[a] == "" {
			t.Errorf("no message for %q", a)
		}
	}
}

func TestIssuesPageSortsAndNamesThings(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	id := seedMapped(t, e, "1111")
	if _, err := q.InsertIssue(ctx, db.InsertIssueParams{Kind: "history_short", BankAccountID: &id,
		DetailJson: store.Str(`{"reason":"the bank gave 90 days"}`), CreatedAt: "2026-11-17T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	entryID, _ := q.InsertLedgerEntry(ctx, db.InsertLedgerEntryParams{BankAccountID: id, RecordID: "r:B1:2026-11-13",
		SourceRecordID: "eb:x:r:B1", Status: "PENDING", State: "written", Fingerprint: "f", TxDate: "2026-11-13",
		Amount: "7", Direction: "DBIT", FirstSeenAt: "t", LastSeenAt: "t", RecordJson: "{}", WfActivityID: store.Str("act")})
	if _, err := q.InsertIssue(ctx, db.InsertIssueParams{Kind: "pending_stale", BankAccountID: &id, LedgerEntryID: &entryID,
		DetailJson: store.Str(`{"reason":"pending for 20 days"}`), CreatedAt: "2026-11-18T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	_, body := e.get(t, "/issues")
	for _, want := range []string{
		"1 needs a decision, 1 for information.",
		"Bank A · …1111",
		"Delete this pending activity from Wealthfolio",
		">Hide (changes nothing)<",
		"<summary>Record id</summary>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(body, "account 1<") || strings.Contains(body, "· account ") {
		t.Error("account shown as a number")
	}
	if strings.Index(body, "Pending for too long") > strings.Index(body, "The bank returned less history than asked") {
		t.Error("the issue needing a decision is not first")
	}
}

// A row the bank may have moved offers its candidate imported rows.
func TestRedateIssueOffersItsCandidates(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	id := seedMapped(t, e, "1111")
	ins := func(rid, state, date string, act *string) int64 {
		eid, err := q.InsertLedgerEntry(ctx, db.InsertLedgerEntryParams{BankAccountID: id, RecordID: rid, SourceRecordID: "eb:x:" + rid,
			Status: "POSTED", State: state, Fingerprint: "f" + rid, TxDate: date, Amount: "3", Direction: "DBIT",
			FirstSeenAt: "t", LastSeenAt: "t", RecordJson: "{}", WfActivityID: act})
		if err != nil {
			t.Fatal(err)
		}
		return eid
	}
	a, b := ins("r:A:2026-11-10", "written", "2026-11-10", store.Str("a1")), ins("r:B:2026-11-12", "written", "2026-11-12", store.Str("a2"))
	held := ins("r:C:2026-11-11", "conflict", "2026-11-11", nil)
	if _, err := q.InsertIssue(ctx, db.InsertIssueParams{Kind: syncer.IssueRedate, BankAccountID: &id, LedgerEntryID: &held,
		DetailJson: store.Str(fmt.Sprintf(`{"reason":"moved?","targets":"%d,%d"}`, a, b)), CreatedAt: "2026-11-17T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	_, body := e.get(t, "/issues")
	for _, want := range []string{"Moved by the bank to another day?", `value="redate"`, fmt.Sprintf(`<option value="%d">2026-11-10`, a),
		fmt.Sprintf(`<option value="%d">2026-11-12`, b), ">Move it to the bank's date<", "Create as a new activity"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(body, `value="match"`) {
		t.Error("offered as a pending match")
	}
}
