package web

import (
	"testing"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
)

func TestConsentOf(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		status, until string
		want          consent
	}{
		{"AUTHORIZED", "2027-05-20T10:00:00Z", consent{Text: "consent until 2027-05-20", Class: "ok"}},
		{"AUTHORIZED", "2026-11-30T10:00:00Z", consent{Text: "consent expires in 10 days", Class: "warn", Renew: true}},
		{"AUTHORIZED", "2026-11-21T10:00:00Z", consent{Text: "consent expires tomorrow", Class: "warn", Renew: true}},
		{"AUTHORIZED", "2026-11-19T10:00:00Z", consent{Text: "consent expired", Class: "err", Renew: true}},
		{"EXPIRED", "2026-11-19T10:00:00Z", consent{Text: "consent expired", Class: "err", Renew: true}},
		{"REVOKED", "2027-05-20T10:00:00Z", consent{Text: "access revoked at the bank", Class: "err", Renew: true}},
		{"CLOSED", "2027-05-20T10:00:00Z", consent{Text: "disconnected", Class: "", Renew: true}},
	}
	for _, c := range cases {
		if got := consentOf(c.status, c.until, now); got != c.want {
			t.Errorf("%s %s: %+v, want %+v", c.status, c.until, got, c.want)
		}
	}
}

func TestRunSummary(t *testing.T) {
	cases := []struct {
		ar   syncer.AccountReport
		want string
	}{
		{syncer.AccountReport{}, "nothing new"},
		{syncer.AccountReport{Unchanged: 4}, "nothing new (4 unchanged)"},
		{syncer.AccountReport{Created: 3, Promoted: 1, Unchanged: 2}, "3 new, 1 pending now booked (2 unchanged)"},
		{syncer.AccountReport{Created: 1, Conflicts: 2, Skipped: map[string]int{"outside_window": 5, normalize.SkipZeroAmount: 1}},
			"1 new, 2 need your decision, 5 skipped: before the start date, 1 skipped: zero amount"},
		{syncer.AccountReport{Redated: 2, Rekeyed: 3, Unchanged: 5}, "2 moved to the bank's new date, 3 linked under the bank's new ids (5 unchanged)"},
	}
	for _, c := range cases {
		if got := runSummary(c.ar); got != c.want {
			t.Errorf("%+v: %q, want %q", c.ar, got, c.want)
		}
	}
}

func TestEveryReasonHasText(t *testing.T) {
	for _, r := range []string{"mapping_moved", "consent", "mapping_invalid", "backfill", "preview_required", "backoff",
		"rate_limited", "vanish_guard", "breaker", syncer.IssueHistoryEmpty} {
		if _, ok := reasonTexts[r]; !ok {
			t.Errorf("no text for reason %q", r)
		}
	}
	for _, k := range []string{normalize.SkipZeroAmount, normalize.SkipBadAmount, normalize.SkipNoDate, normalize.SkipStatus,
		normalize.SkipOtherCurrency, normalize.SkipNoDirection, "outside_window", "duplicate_id"} {
		if _, ok := skipTexts[k]; !ok {
			t.Errorf("no text for skip reason %q", k)
		}
	}
}

func TestSyncMessage(t *testing.T) {
	ok := func(created int) syncer.AccountReport {
		return syncer.AccountReport{Status: syncer.StatusOK, Created: created}
	}
	cases := []struct {
		accts []syncer.AccountReport
		want  string
	}{
		{[]syncer.AccountReport{ok(0), ok(0)}, "Sync finished: nothing new."},
		{[]syncer.AccountReport{ok(1), ok(0)}, "Imported 1 transaction into 1 account."},
		{[]syncer.AccountReport{ok(4), ok(2)}, "Imported 6 transactions into 2 accounts."},
		{[]syncer.AccountReport{ok(2), {Status: syncer.StatusSkipped, Reason: "preview_required"}, {Status: syncer.StatusError}},
			"Imported 2 transactions into 1 account. 1 account waits for its first import: open Accounts. 1 account had a problem: see below."},
		{[]syncer.AccountReport{ok(0), {Status: syncer.StatusSkipped, Reason: "consent"}}, "Sync finished: nothing new. 1 account had a problem: see below."},
	}
	for _, c := range cases {
		if got := syncMessage(&syncer.Report{Accounts: c.accts}); got != c.want {
			t.Errorf("%q, want %q", got, c.want)
		}
	}
}

func TestImportMessage(t *testing.T) {
	cases := []struct {
		ar       syncer.AccountReport
		leftOut  int
		key, msg string
	}{
		{syncer.AccountReport{Status: syncer.StatusOK, Created: 12}, 3, "msg", "Imported 12 transactions; 3 left out."},
		{syncer.AccountReport{Status: syncer.StatusOK, Created: 1, Opening: &syncer.Opening{Type: "DEPOSIT", Amount: "150", Date: "2026-11-02"}}, 0, "msg",
			"Imported 1 transaction. Opening balance: a deposit of 150 EUR on 2026-11-02."},
		{syncer.AccountReport{Status: syncer.StatusOK, Created: 2, OpeningSkipped: "the bank balance has no date"}, 0, "msg",
			"Imported 2 transactions. Opening balance not created: the bank balance has no date."},
		{syncer.AccountReport{Status: syncer.StatusSkipped, Reason: "vanish_guard"}, 2, "err", "Nothing imported: paused: imported activities vanished from Wealthfolio."},
		{syncer.AccountReport{Status: syncer.StatusError, Error: "HTTP 500"}, 0, "err", "Nothing imported: HTTP 500."},
		{syncer.AccountReport{Status: syncer.StatusPartial, Created: 1, WriteFailed: 1}, 0, "err",
			"Imported 1 transaction. Some transactions could not be imported: see the run below."},
	}
	for _, c := range cases {
		key, msg := importMessage(&syncer.Report{Accounts: []syncer.AccountReport{c.ar}}, c.leftOut, "EUR")
		if key != c.key || msg != c.msg {
			t.Errorf("%s %q, want %s %q", key, msg, c.key, c.msg)
		}
	}
}

func TestGapText(t *testing.T) {
	for gap, want := range map[string]string{
		"12.3":  "Wealthfolio is 12.30 EUR lower than the bank",
		"-5":    "Wealthfolio is 5.00 EUR higher than the bank",
		"0":     "matches the bank",
		"0.001": "Wealthfolio is 0.001 EUR lower than the bank",
		"x":     "gap x",
	} {
		if got := gapText(gap, "EUR"); got != want {
			t.Errorf("%s: %q, want %q", gap, got, want)
		}
	}
}

func TestSince(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	for ts, want := range map[string]string{
		"2026-11-22T11:59:40Z": "just now",
		"2026-11-22T11:55:00Z": "5 min ago",
		"2026-11-22T10:00:00Z": "2 h ago",
		"2026-11-21T09:00:00Z": "yesterday",
		"2026-11-19T12:00:00Z": "3 days ago",
		"2026-10-01T12:00:00Z": "2026-10-01",
		"bad":                  "bad",
	} {
		if got := since(ts, now); got != want {
			t.Errorf("%s: %q, want %q", ts, got, want)
		}
	}
}
