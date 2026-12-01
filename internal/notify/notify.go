// Package notify sends alerts through Shoutrrr (DESIGN.md §12.2). Messages
// carry account labels and counts only: never amounts, IBANs or counterparties.
// Each alert has a de-duplication key so it is sent once.
package notify

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nicholas-fedor/shoutrrr"
	"github.com/nicholas-fedor/shoutrrr/pkg/types"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
)

// SendFunc delivers one message to one Shoutrrr URL.
type SendFunc func(ctx context.Context, url, title, message string) error

// Notifier sends de-duplicated alerts.
type Notifier struct {
	URLs    []string
	Store   *store.Store
	BaseURL string // public UI URL, linked in messages
	Log     *slog.Logger
	Send    SendFunc
	Now     func() time.Time
	// ConsentWarningDays: warn this many days before a consent expires.
	ConsentWarningDays []int

	override atomic.Pointer[targets] // set by SetTargets
}

type targets struct {
	urls []string
	days []int
}

// SetTargets replaces the destinations and the consent warning thresholds;
// it is safe while notifications are sent.
func (n *Notifier) SetTargets(urls []string, consentWarningDays []int) {
	n.override.Store(&targets{urls: urls, days: consentWarningDays})
}

func (n *Notifier) urls() []string {
	if t := n.override.Load(); t != nil {
		return t.urls
	}
	return n.URLs
}

func (n *Notifier) warningDays() []int {
	if t := n.override.Load(); t != nil {
		return t.days
	}
	return n.ConsentWarningDays
}

// ShoutrrrSend is the production SendFunc.
func ShoutrrrSend(ctx context.Context, url, title, message string) error {
	return shoutrrr.SendContext(ctx, url, message, &types.Params{"title": title})
}

// ReadURLs reads one Shoutrrr URL per line ('#' comments and blank lines ignored).
func ReadURLs(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var urls []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			urls = append(urls, line)
		}
	}
	return urls, sc.Err()
}

func (n *Notifier) now() time.Time {
	if n.Now != nil {
		return n.Now()
	}
	return time.Now()
}

// Enabled reports whether any destination is configured.
func (n *Notifier) Enabled() bool { return n != nil && len(n.urls()) > 0 }

// Notify sends a message once per key (empty key: always). It returns whether
// the message was sent.
func (n *Notifier) Notify(ctx context.Context, key, title, message string) (bool, error) {
	if !n.Enabled() {
		return false, nil
	}
	if key != "" {
		inserted, err := n.Store.Q.MarkNotificationSent(ctx, db.MarkNotificationSentParams{DedupeKey: key, SentAt: n.now().UTC().Format(time.RFC3339)})
		if err != nil {
			return false, err
		}
		if inserted == 0 {
			return false, nil // already sent
		}
	}
	if n.BaseURL != "" {
		message += "\n" + strings.TrimRight(n.BaseURL, "/") + "/"
	}
	urls := n.urls()
	var errs []error
	for _, u := range urls {
		sendCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := n.Send(sendCtx, u, title, message)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("notification to %s failed: %w", scheme(u), err))
		}
	}
	if len(errs) == len(urls) && key != "" {
		// Nothing delivered: allow a retry next time.
		_ = n.Store.Q.UnmarkNotificationSent(ctx, key)
	}
	err := errors.Join(errs...)
	if err != nil && n.Log != nil {
		n.Log.Warn("notification failed", "error", err)
	}
	return len(errs) < len(urls), err
}

// scheme returns only the service part of a URL (never log tokens).
func scheme(u string) string {
	if s, _, ok := strings.Cut(u, "://"); ok {
		return s
	}
	return "notification URL"
}

func (n *Notifier) accountName(ctx context.Context, id int64) string {
	if a, err := n.Store.Q.GetBankAccount(ctx, id); err == nil && a.DisplayName != nil {
		return *a.DisplayName
	}
	return fmt.Sprintf("bank account %d", id)
}

// AfterRun reports a finished sync run: failures, rate limits, exhausted
// budgets and new issues.
func (n *Notifier) AfterRun(ctx context.Context, rep *syncer.Report) {
	if !n.Enabled() || rep == nil {
		return
	}
	today := n.now().Format(time.DateOnly)
	if rep.Status == syncer.StatusError && len(rep.Accounts) == 0 {
		// The run failed before reaching any account (Wealthfolio unreachable,
		// wrong password, unsupported version, ...): nothing synced at all.
		_, _ = n.Notify(ctx, "run_failed:"+today, "Bank sync failed",
			"No account was synced: the sidecar could not use Wealthfolio or its database. It will retry at the next "+
				"scheduled run; see the Runs page for the error.")
	}
	for _, a := range rep.Accounts {
		name := n.accountName(ctx, a.BankAccountID)
		switch {
		case a.Status == syncer.StatusError:
			_, _ = n.Notify(ctx, fmt.Sprintf("sync_failed:%d:%s", a.BankAccountID, today),
				"Bank sync failed", fmt.Sprintf("Syncing %s failed. It will be retried automatically; see the Runs page for details.", name))
		case a.Reason == "rate_limited":
			_, _ = n.Notify(ctx, fmt.Sprintf("rate_limited:%d:%s", a.BankAccountID, today),
				"Bank rate limit reached", fmt.Sprintf("The bank limited requests for %s. The next attempt is in about 6 hours; Sync now from a public address is not limited.", name))
		case a.Reason == "breaker":
			_, _ = n.Notify(ctx, fmt.Sprintf("breaker:%d:%s", a.BankAccountID, today),
				"Possible duplicate import held back", fmt.Sprintf("%s: the bank returned many transactions for a period that was already imported, as if it changed its transaction ids. Nothing was imported; see the Issues page.", name))
		case a.Reason == "vanish_guard" || a.Reason == "mapping_invalid":
			_, _ = n.Notify(ctx, fmt.Sprintf("%s:%d:%s", a.Reason, a.BankAccountID, today),
				"Bank sync paused", fmt.Sprintf("Syncing %s is paused: its Wealthfolio account changed (archived, deleted or many activities removed). See the Issues page.", name))
		}
	}
	if count, err := n.Store.Q.CountIssuesSince(ctx, rep.Started); err == nil && count > 0 {
		_, _ = n.Notify(ctx, fmt.Sprintf("issues:%d", rep.RunID), "Bank sync needs your attention",
			fmt.Sprintf("%d new issue(s) need a decision (unmatched or changed transactions, balance gaps). Open the Issues page.", count))
	}
}

// CheckConsents warns before consents expire and when connections are lost.
func (n *Notifier) CheckConsents(ctx context.Context, lost []db.EbSession) {
	if !n.Enabled() {
		return
	}
	for _, s := range lost {
		_, _ = n.Notify(ctx, "consent_lost:"+s.SessionID, "Bank connection lost",
			fmt.Sprintf("The connection to %s is %s. Re-authorise it from the Connect page to keep syncing.", s.AspspName, strings.ToLower(s.Status)))
	}
	sessions, err := n.Store.Q.ListSessions(ctx)
	if err != nil {
		return
	}
	now := n.now()
	for _, s := range sessions {
		if s.Status != "AUTHORIZED" {
			continue
		}
		until, err := time.Parse(time.RFC3339, s.ValidUntil)
		if err != nil {
			continue
		}
		days := int(until.Sub(now).Hours() / 24)
		// Warn once at the closest threshold reached; larger thresholds are
		// marked as done so they are not sent afterwards.
		ths := sortedAsc(n.warningDays())
		for i, th := range ths {
			if days > th {
				continue
			}
			_, _ = n.Notify(ctx, fmt.Sprintf("consent:%s:%d", s.SessionID, th), "Bank connection expires soon",
				fmt.Sprintf("The connection to %s expires in %d day(s) (%s). Re-authorise it from the Connect page.", s.AspspName, max(days, 0), until.Format(time.DateOnly)))
			for _, bigger := range ths[i+1:] {
				_, _ = n.Store.Q.MarkNotificationSent(ctx, db.MarkNotificationSentParams{
					DedupeKey: fmt.Sprintf("consent:%s:%d", s.SessionID, bigger), SentAt: now.UTC().Format(time.RFC3339)})
			}
			break
		}
	}
}

func sortedAsc(v []int) []int {
	out := append([]int(nil), v...)
	sort.Ints(out)
	return out
}
