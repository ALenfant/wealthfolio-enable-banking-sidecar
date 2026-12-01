package web

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

func TestTransfersSection(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	_, body := e.get(t, "/settings")
	sec := section(t, body, "transfers")
	for _, want := range []string{
		"Turn transfers between my synced accounts into Wealthfolio transfers",
		`type="checkbox" name="transfers.link"`, `type="hidden" name="transfers.link" value=""`,
		`name="transfers.keywords"`, `placeholder="default: VIR, VIREMENT, TRANSFER, TRANSFERT"`,
		`name="transfers.window_days"`, "Unlink", "Wealthfolio 3.13.1",
	} {
		if !strings.Contains(sec, want) {
			t.Errorf("transfers section lacks %q:\n%s", want, sec)
		}
	}
	if regexp.MustCompile(`name="transfers.link"[^>]*checked`).MatchString(sec) {
		t.Error("linking shown on by default")
	}

	// Switch on: the checkbox posts "on" after the hidden empty value.
	resp, _ := e.post(t, "/settings/transfers", url.Values{"transfers.link": {"", "on"}, "transfers.keywords": {"VIR, TFR"}, "transfers.window_days": {"2"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save: %d", resp.StatusCode)
	}
	tu := e.app.Engine.TuningNow()
	if !tu.TransfersLink || strings.Join(tu.TransferKeywords, ",") != "VIR,TFR" || tu.TransferWindowDays != 2 || tu.TransfersSince == "" {
		t.Fatalf("tuning %+v", tu)
	}
	_, body = e.get(t, "/settings")
	if sec := section(t, body, "transfers"); !regexp.MustCompile(`name="transfers.link"[^>]*checked`).MatchString(sec) || !strings.Contains(sec, `value="VIR, TFR"`) {
		t.Errorf("saved values not shown:\n%s", sec)
	}

	// Unchecked: only the hidden value is posted, which turns it off.
	e.post(t, "/settings/transfers", url.Values{"transfers.link": {""}, "transfers.keywords": {"VIR, TFR"}, "transfers.window_days": {"2"}})
	if e.app.Engine.TuningNow().TransfersLink {
		t.Fatal("unchecking did not turn linking off")
	}

	resp, body = e.post(t, "/settings/transfers", url.Values{"transfers.link": {""}, "transfers.keywords": {"VIR INST"}, "transfers.window_days": {"9"}})
	sec = section(t, body, "transfers")
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(sec, "Must be between 0 and 7") || !strings.Contains(sec, "not a single word") {
		t.Errorf("errors not in place: %d\n%s", resp.StatusCode, sec)
	}
}

func TestLockedTransferSwitch(t *testing.T) {
	e := newEnv(t)
	e.app.Locks = config.Locks{"transfers.link": "WFEB_TRANSFERS_LINK"}
	e.login(t)
	_, body := e.get(t, "/settings")
	sec := section(t, body, "transfers")
	if !strings.Contains(sec, "Set by <code>WFEB_TRANSFERS_LINK</code>") ||
		!regexp.MustCompile(`type="checkbox" name="transfers.link"[^>]*disabled`).MatchString(sec) ||
		strings.Contains(sec, `type="hidden" name="transfers.link"`) {
		t.Errorf("locked switch:\n%s", sec)
	}
}

func TestRunsPageShowsLinkedTransfers(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	run, _ := q.InsertRun(ctx, db.InsertRunParams{Trigger: "schedule", StartedAt: "2026-11-21T06:00:00Z"})
	_ = q.FinishRun(ctx, db.FinishRunParams{FinishedAt: store.Str("2026-11-21T06:00:05Z"), Status: store.Str("ok"), ID: run,
		ReportJson: store.Str(`{"accounts":[],"transfers":{"linked":2,"failed":1}}`)})
	old, _ := q.InsertRun(ctx, db.InsertRunParams{Trigger: "schedule", StartedAt: "2026-11-20T06:00:00Z"})
	_ = q.FinishRun(ctx, db.FinishRunParams{FinishedAt: store.Str("2026-11-20T06:00:05Z"), Status: store.Str("ok"), ID: old,
		ReportJson: store.Str(`{"accounts":[],"transfers":{"linked":0,"unsupported":true}}`)})
	_, body := e.get(t, "/runs")
	for _, want := range []string{"Linked 2 transfers", "1 could not be linked (see Issues)", "Transfers were not linked: Wealthfolio 3.13.1 or later is needed"} {
		if !strings.Contains(body, want) {
			t.Errorf("runs page lacks %q", want)
		}
	}
}

// Hiding a refused transfer is how it is retried, so its button says so;
// other issues keep the plain Hide button.
func TestRefusedTransferIssueHideRetries(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	id := seedMapped(t, e, "1111")
	entryID, _ := q.InsertLedgerEntry(ctx, db.InsertLedgerEntryParams{BankAccountID: id, RecordID: "r:T1:2026-11-13",
		SourceRecordID: "eb:x:r:T1", Status: "POSTED", State: "written", Fingerprint: "f", TxDate: "2026-11-13",
		Amount: "7", Direction: "DBIT", FirstSeenAt: "t", LastSeenAt: "t", RecordJson: "{}", WfActivityID: store.Str("act")})
	if _, err := q.InsertIssue(ctx, db.InsertIssueParams{Kind: "transfer_link", BankAccountID: &id, LedgerEntryID: &entryID,
		DetailJson: store.Str(`{"reason":"refused"}`), CreatedAt: "2026-11-17T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.InsertIssue(ctx, db.InsertIssueParams{Kind: "history_short", BankAccountID: &id,
		DetailJson: store.Str(`{"reason":"short"}`), CreatedAt: "2026-11-17T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	_, body := e.get(t, "/issues")
	if strings.Count(body, ">Hide and retry on the next sync<") != 1 || strings.Count(body, ">Hide (changes nothing)<") != 1 {
		t.Errorf("hide buttons:\n%s", body)
	}
}

func TestRunsPageSeparatesUnreadableTransfers(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	run, _ := q.InsertRun(ctx, db.InsertRunParams{Trigger: "schedule", StartedAt: "2026-11-21T06:00:00Z"})
	_ = q.FinishRun(ctx, db.FinishRunParams{FinishedAt: store.Str("2026-11-21T06:00:05Z"), Status: store.Str("ok"), ID: run,
		ReportJson: store.Str(`{"accounts":[],"transfers":{"linked":0,"skipped":1,"retry":2}}`)})
	_, body := e.get(t, "/runs")
	for _, want := range []string{"1 left alone: changed in Wealthfolio.", "2 will be retried: Wealthfolio could not be read."} {
		if !strings.Contains(body, want) {
			t.Errorf("runs page lacks %q", want)
		}
	}
}

// A refused form shows the switch as posted, whether "on" or "true".
func TestRefusedTransfersFormKeepsTheSwitch(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	for _, v := range []string{"on", "true"} {
		_, body := e.post(t, "/settings/transfers", url.Values{"transfers.link": {"", v}, "transfers.keywords": {"VIR"}, "transfers.window_days": {"9"}})
		if !regexp.MustCompile(`type="checkbox" name="transfers.link"[^>]*checked`).MatchString(section(t, body, "transfers")) {
			t.Errorf("%q: switch shown off on the refused form", v)
		}
	}
}

func TestRunsPageShowsMovedAndRelinkedRows(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	run, _ := q.InsertRun(ctx, db.InsertRunParams{Trigger: "schedule", StartedAt: "2026-11-21T06:00:00Z"})
	_ = q.FinishRun(ctx, db.FinishRunParams{FinishedAt: store.Str("2026-11-21T06:00:05Z"), Status: store.Str("ok"), ID: run,
		ReportJson: store.Str(`{"accounts":[{"bank_account_id":1,"status":"ok","window":["2026-11-10","2026-11-21"],"redated":2,"rekeyed":3}]}`)})
	_, body := e.get(t, "/runs")
	for _, want := range []string{"2 moved to the bank&#39;s new date", `data-label="Moved">2<`, `data-label="Relinked">3<`} {
		if !strings.Contains(body, want) {
			t.Errorf("runs page lacks %q", want)
		}
	}
}
