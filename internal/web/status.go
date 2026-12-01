package web

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/buildinfo"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
)

// statusRun is the last run in GET /status.
type statusRun struct {
	ID       int64  `json:"id"`
	Trigger  string `json:"trigger"`
	Status   string `json:"status"`
	Started  string `json:"started"`
	Finished string `json:"finished,omitempty"`
	Error    string `json:"error,omitempty"`
}

// statusAccount is one mapped bank account in GET /status: states and dates,
// never amounts (DESIGN.md §12.3).
type statusAccount struct {
	BankAccountID  int64  `json:"bank_account_id"`
	Name           string `json:"name"`
	Enabled        bool   `json:"enabled"`
	LastStatus     string `json:"status,omitempty"`
	LastReason     string `json:"reason,omitempty"`
	Checkpoint     string `json:"checkpoint,omitempty"`
	ConsentStatus  string `json:"consent_status,omitempty"`
	ConsentExpires string `json:"consent_valid_until,omitempty"`
	Paused         bool   `json:"paused"`                 // stopped until the user acts (breaker, vanish guard, …)
	LastSuccess    string `json:"last_success,omitempty"` // last sync that completed
	Stale          bool   `json:"stale"`                  // no completed sync for 48 h
}

type statusBody struct {
	Version string `json:"version"`
	// Healthy: the last run finished within 48 h without a run-level error, no
	// enabled account is paused, and each one completed a sync within 48 h.
	Healthy    bool            `json:"healthy"`
	LastRun    *statusRun      `json:"last_run,omitempty"`
	Accounts   []statusAccount `json:"accounts"`
	OpenIssues int             `json:"open_issues"`
	// The Wealthfolio version of the last run, and whether the sidecar's
	// contract tests verified it (a warning, not a health failure).
	WealthfolioVersion    string `json:"wealthfolio_version,omitempty"`
	WealthfolioUnverified bool   `json:"wealthfolio_unverified,omitempty"`
}

// statusAllowed accepts a UI session or the monitoring bearer token.
func (s *Server) statusAllowed(r *http.Request) bool {
	if s.disabled || s.sessionValid(r) {
		return true
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && s.statusToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(s.statusToken)) == 1
}

// status serves GET /status for monitoring (Uptime Kuma, scripts).
func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	if !s.statusAllowed(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="wfeb"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	ctx := r.Context()
	q := s.App.Store.Q
	body := statusBody{Version: buildinfo.String(), Accounts: []statusAccount{}}
	// Each account's latest report, from the recent runs: a run restricted to
	// one account must not hide another account's pause.
	last := map[int64]syncer.AccountReport{}
	runs, err := q.ListRuns(ctx, 100)
	if err == nil {
		for _, run := range runs {
			if run.ReportJson == nil || run.Trigger == "preview" {
				continue
			}
			var rep syncer.Report
			if json.Unmarshal([]byte(*run.ReportJson), &rep) != nil {
				continue
			}
			for _, a := range rep.Accounts {
				if _, ok := last[a.BankAccountID]; !ok {
					last[a.BankAccountID] = a
				}
			}
		}
	}
	if err == nil && len(runs) > 0 {
		run := runs[0]
		lr := &statusRun{ID: run.ID, Trigger: run.Trigger, Status: deref(run.Status), Started: run.StartedAt, Finished: deref(run.FinishedAt)}
		if run.ReportJson != nil {
			var rep syncer.Report
			if json.Unmarshal([]byte(*run.ReportJson), &rep) == nil {
				lr.Error = rep.Error
				body.WealthfolioVersion, body.WealthfolioUnverified = rep.WFVersion, rep.WFUnverified
			}
		}
		body.LastRun = lr
		if t, err := time.Parse(time.RFC3339, lr.Finished); err == nil {
			body.Healthy = lr.Status != syncer.StatusError && s.Now().Sub(t) < 48*time.Hour
		}
	}
	if rows, err := s.accountRows(ctx); err == nil {
		for _, row := range rows {
			if row.Mapping == nil {
				continue
			}
			a := statusAccount{BankAccountID: row.Account.ID, Name: deref(row.Account.DisplayName), Enabled: row.Mapping.Enabled == 1,
				Checkpoint: deref(row.Mapping.CheckpointDate)}
			if rep, ok := last[row.Account.ID]; ok {
				a.LastStatus, a.LastReason = rep.Status, rep.Reason
				a.Paused = rep.Status == syncer.StatusSkipped && syncer.PausedReasons[rep.Reason]
			}
			since := row.Mapping.CreatedAt // a new mapping gets 48 h for its first import
			if row.Mapping.LastSuccessAt != nil {
				a.LastSuccess, since = *row.Mapping.LastSuccessAt, *row.Mapping.LastSuccessAt
			}
			if t, err := time.Parse(time.RFC3339, since); err == nil && s.Now().Sub(t) > 48*time.Hour {
				a.Stale = true
			}
			if a.Enabled && (a.Paused || a.Stale) {
				body.Healthy = false
			}
			if len(row.Sources) > 0 {
				a.ConsentStatus, a.ConsentExpires = row.Sources[0].Status, row.Sources[0].ValidUntil
			}
			body.Accounts = append(body.Accounts, a)
		}
	}
	if issues, err := q.ListOpenIssues(ctx); err == nil {
		body.OpenIssues = len(issues)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if !body.Healthy { // no run yet, failed or stale: monitors alert on the status code
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(body)
}
