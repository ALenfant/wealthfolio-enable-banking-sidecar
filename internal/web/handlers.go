package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/connect"
	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// Countries offered in the connect wizard (Enable Banking coverage, EEA + UK).
var countries = []string{"AT", "BE", "BG", "CY", "CZ", "DE", "DK", "EE", "ES", "FI", "FR", "GB", "GR", "HR", "HU",
	"IE", "IS", "IT", "LI", "LT", "LU", "LV", "MT", "NL", "NO", "PL", "PT", "RO", "SE", "SI", "SK"}

// --- dashboard ------------------------------------------------------------------------

type accountRow struct {
	Account   db.BankAccount
	Mapping   *db.Mapping
	Sources   []db.ListSourcesForAccountRow
	Origins   []accountOrigin
	MappedTo  string           // Wealthfolio "profile / account" of the mapping, on the accounts page
	MergeInto []db.BankAccount // imported accounts this one may be (same currency)
	Form      *mappingForm     // the refused mapping form of this account, as posted
	Chosen    *wfTarget        // the target selected in the form: posted, else mapped
	Saved     string           // confirmation of the last save of this account
}

// mappingForm is a mapping form sent back with its error.
type mappingForm struct {
	AccountID              int64
	Target, Start          string
	ImportPending, Enabled bool
	ConfirmOverlap         bool
	Error                  string
	Need                   string // the confirmation that would accept it: "overlap" or "shared"
}

// accountOrigin is one connection that lists the account.
type accountOrigin struct {
	Bank, Country, Owner, AppID, AppName, Status, ValidUntil string
	Consent                                                  consent
}

// Label is the account's short name: bank and masked IBAN, else the bank's
// name for it.
func (r accountRow) Label() string {
	if b := r.Bank(); b != "" {
		return b + " · " + deref(r.Account.IbanMasked)
	}
	return deref(r.Account.DisplayName)
}

// Bank is the name of the bank of the account's first connection.
func (r accountRow) Bank() string {
	if len(r.Origins) == 0 {
		return ""
	}
	return r.Origins[0].Bank
}

type runRow struct {
	Run    db.Run
	Report *syncer.Report
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := s.App.Store.Q
	apps, _ := q.ListEBApps(ctx)
	sessions := s.sessionRows(ctx)
	accounts, err := s.accountRows(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	runs := s.recentRuns(ctx, 5)
	issues, _ := q.ListOpenIssues(ctx)
	next := ""
	if s.NextSync != nil {
		if t := s.NextSync(); !t.IsZero() {
			next = t.In(s.App.Location).Format("2006-01-02 15:04 MST")
		}
	}
	s.render(w, r, "dashboard", http.StatusOK, pageData{Title: "Dashboard", Nav: "dashboard", Data: map[string]any{
		"Apps": apps, "Sessions": sessions, "Accounts": accounts, "Runs": runs, "IssueCount": len(issues), "NextSync": next,
		"Setup": setupSteps(apps, sessions, accounts), "Unverified": s.unverifiedWealthfolio(ctx),
	}})
}

// unverifiedWealthfolio returns the Wealthfolio version of the last run if
// the sidecar's contract tests have not verified it.
func (s *Server) unverifiedWealthfolio(ctx context.Context) string {
	runs, err := s.App.Store.Q.ListRuns(ctx, 1)
	if err != nil || len(runs) == 0 || runs[0].ReportJson == nil {
		return ""
	}
	var rep syncer.Report
	if json.Unmarshal([]byte(*runs[0].ReportJson), &rep) != nil || !rep.WFUnverified {
		return ""
	}
	return rep.WFVersion
}

type sessionRow struct {
	db.EbSession
	Owner   string
	Consent consent
}

func (s *Server) sessionRows(ctx context.Context) []sessionRow {
	sessions, _ := s.App.Store.Q.ListSessions(ctx)
	out := make([]sessionRow, 0, len(sessions))
	for _, sess := range sessions {
		row := sessionRow{EbSession: sess, Owner: s.App.EB.Owner(sess.AppID),
			Consent: consentOf(sess.Status, sess.ValidUntil, s.Now().In(s.App.Location))}
		out = append(out, row)
	}
	return out
}

func (s *Server) disconnect(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sess, err := s.App.Store.Q.GetSession(ctx, r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if c, ok := s.App.EB.Get(sess.AppID); ok {
		if err := c.DeleteSession(ctx, sess.SessionID); err != nil && !errors.Is(err, eb.ErrSessionInvalid) {
			redirectMsg(w, r, "/", "err", "Could not close the connection: "+err.Error())
			return
		}
	}
	now := s.Now().UTC().Format(time.RFC3339)
	if err := s.App.Store.Q.SetSessionStatus(ctx, db.SetSessionStatusParams{Status: eb.SessionClosed,
		LastCheckedAt: &now, ClosedAt: &now, SessionID: sess.SessionID}); err != nil {
		s.fail(w, r, err)
		return
	}
	redirectMsg(w, r, "/", "msg", "Disconnected "+sess.AspspName+". Its accounts stop syncing; already imported activities stay in Wealthfolio.")
}

func (s *Server) accountRows(ctx context.Context) ([]accountRow, error) {
	q := s.App.Store.Q
	accts, err := q.ListBankAccounts(ctx)
	if err != nil {
		return nil, err
	}
	appNames := map[string]string{}
	if apps, err := q.ListEBApps(ctx); err == nil {
		for _, a := range apps {
			appNames[a.AppID] = deref(a.Name)
		}
	}
	rows := make([]accountRow, 0, len(accts))
	for _, a := range accts {
		row := accountRow{Account: a}
		if m, err := q.GetMapping(ctx, a.ID); err == nil {
			row.Mapping = &m
		}
		row.Sources, _ = q.ListSourcesForAccount(ctx, a.ID)
		for _, src := range row.Sources {
			row.Origins = append(row.Origins, accountOrigin{Bank: src.AspspName, Country: src.AspspCountry,
				Owner: s.App.EB.Owner(src.AppID), AppID: src.AppID, AppName: appNames[src.AppID], Status: src.Status, ValidUntil: src.ValidUntil,
				Consent: consentOf(src.Status, src.ValidUntil, s.Now().In(s.App.Location))})
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		bi, bj := strings.ToLower(rows[i].Bank()), strings.ToLower(rows[j].Bank())
		if bi != bj {
			return bi < bj
		}
		return rows[i].Account.ID < rows[j].Account.ID
	})
	return rows, nil
}

func (s *Server) recentRuns(ctx context.Context, n int64) []runRow {
	runs, _ := s.App.Store.Q.ListRuns(ctx, n)
	out := make([]runRow, 0, len(runs))
	for _, run := range runs {
		rr := runRow{Run: run}
		if run.ReportJson != nil {
			var rep syncer.Report
			if json.Unmarshal([]byte(*run.ReportJson), &rep) == nil {
				rr.Report = &rep
			}
		}
		out = append(out, rr)
	}
	return out
}

// backTo is the page the request came from, when it is on this site.
func backTo(r *http.Request) string {
	if u, err := url.Parse(r.Referer()); err == nil && u.Host == r.Host && u.Path != "" {
		return u.RequestURI()
	}
	return "/"
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	s.App.Log.Error("request failed", "path", r.URL.Path, "error", err)
	s.render(w, r, "error", http.StatusInternalServerError, pageData{Title: "Error", Error: err.Error(), Data: backTo(r)})
}

// --- connect wizard (DESIGN.md §5.4) -----------------------------------------------------

type appOption struct{ ID, Owner string }

func (s *Server) appOptions() []appOption {
	var out []appOption
	for id, owner := range s.App.EB.Owners() {
		out = append(out, appOption{ID: id, Owner: owner})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Owner < out[j].Owner })
	return out
}

func (s *Server) connectPage(w http.ResponseWriter, r *http.Request) {
	appID, country := r.URL.Query().Get("app"), strings.ToUpper(r.URL.Query().Get("country"))
	apps := s.appOptions()
	if appID == "" && len(apps) > 0 {
		appID = apps[0].ID // the option the selector shows as selected
	}
	data := map[string]any{
		"Apps": apps, "Countries": countries, "App": appID, "Country": country, "Bank": r.URL.Query().Get("bank"),
		"MaxDays": s.App.Settings().ConsentMaxDays, "Redirect": s.App.Connect.RedirectURL(),
	}
	var errMsg string
	if appID != "" && country != "" {
		banks, err := s.listBanks(r.Context(), appID, country)
		if err != nil {
			errMsg = err.Error()
		}
		data["Banks"] = banks
	}
	s.render(w, r, "connect", http.StatusOK, pageData{Title: "Connect a bank", Nav: "connect", Error: errMsg, Data: data})
}

func (s *Server) listBanks(ctx context.Context, appID, country string) ([]eb.ASPSP, error) {
	c, ok := s.App.EB.Get(appID)
	if !ok {
		return nil, errors.New("unknown application")
	}
	banks, err := c.ASPSPs(ctx, country)
	if err != nil {
		return nil, fmt.Errorf("could not list banks: %w", err)
	}
	sort.Slice(banks, func(i, j int) bool { return strings.ToLower(banks[i].Name) < strings.ToLower(banks[j].Name) })
	return banks, nil
}

// connectBanks returns the bank <option>s as an htmx fragment.
func (s *Server) connectBanks(w http.ResponseWriter, r *http.Request) {
	banks, err := s.listBanks(r.Context(), r.URL.Query().Get("app"), strings.ToUpper(r.URL.Query().Get("country")))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	t := s.pages["connect"]
	if err != nil {
		_ = t.ExecuteTemplate(w, "bank-options", map[string]any{"Error": err.Error()})
		return
	}
	_ = t.ExecuteTemplate(w, "bank-options", map[string]any{"Banks": banks})
}

func (s *Server) connectStart(w http.ResponseWriter, r *http.Request) {
	days, _ := strconv.Atoi(r.PostFormValue("days"))
	appID := r.PostFormValue("app")
	if apps := s.appOptions(); appID == "" && len(apps) == 1 {
		appID = apps[0].ID // a page rendered without the field set
	}
	authURL, err := s.App.Connect.Start(r.Context(), connect.StartRequest{
		AppID: appID, Country: r.PostFormValue("country"), Bank: r.PostFormValue("bank"),
		ConsentDays: days, PSU: s.psuHeaders(r),
	})
	if err != nil {
		s.App.Log.Warn("authorisation start failed", "error", err)
		redirectMsg(w, r, "/connect", "err", connectError(err))
		return
	}
	http.Redirect(w, r, authURL, http.StatusSeeOther)
}

func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	res, err := s.App.Connect.CompleteFromQuery(r.Context(), r.URL.Query())
	s.afterConnect(w, r, res, err)
}

func (s *Server) connectPaste(w http.ResponseWriter, r *http.Request) {
	res, err := s.App.Connect.CompleteFromPaste(r.Context(), r.PostFormValue("url"))
	s.afterConnect(w, r, res, err)
}

func (s *Server) afterConnect(w http.ResponseWriter, r *http.Request, res *connect.Result, err error) {
	if err != nil {
		s.App.Log.Warn("authorisation failed", "error", err)
		redirectMsg(w, r, "/connect", "err", connectError(err))
		return
	}
	s.App.Log.Info("bank connected", "bank", res.Bank, "accounts", len(res.Accounts), "valid_until", res.ValidUntil)
	redirectMsg(w, r, "/accounts", "msg", fmt.Sprintf("Connected %s: %s. Map them below and preview their first import within the hour: banks often give the full history only right after connecting.", res.Bank, plural(len(res.Accounts), "account")))
}

// --- account mapping (DESIGN.md §10.1–10.2) ---------------------------------------------

// wfTarget is a Wealthfolio account a bank account can be mapped to.
type wfTarget struct {
	ProfileID, ProfileName   string
	AccountID, Name          string
	Type, Currency, Tracking string
	LastActivity             string // YYYY-MM-DD or ""
	SuggestedStart           string
}

func (t wfTarget) Value() string { return t.ProfileID + "|" + t.AccountID }

// wfTargets lists eligible Wealthfolio accounts in every reachable profile:
// CASH or CREDIT_CARD, not tracked by holdings, active and not archived.
func (s *Server) wfTargets(ctx context.Context) ([]wfTarget, []string, error) {
	s.wfMu.Lock()
	defer s.wfMu.Unlock()
	c := s.App.WFUI
	st, err := c.ProfileState(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("Wealthfolio: %w", err)
	}
	var out []wfTarget
	var warnings []string
	for _, p := range st.Profiles {
		c.UseProfile(p.ID)
		accts, err := c.Accounts(ctx, false)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("Profile %q is not available: %v", p.Name, err))
			continue
		}
		for _, a := range accts {
			if (a.AccountType != wf.AccountTypeCash && a.AccountType != wf.AccountTypeCreditCard) ||
				a.TrackingMode == wf.TrackingHoldings || a.IsArchived || !a.IsActive {
				continue
			}
			t := wfTarget{ProfileID: p.ID, ProfileName: p.Name, AccountID: a.ID, Name: a.Name,
				Type: a.AccountType, Currency: a.Currency, Tracking: a.TrackingMode}
			if last := lastManualActivity(ctx, c, a.ID, s.App.Location); last != "" {
				t.LastActivity = last
				if d, err := time.Parse(time.DateOnly, last); err == nil {
					t.SuggestedStart = d.AddDate(0, 0, 1).Format(time.DateOnly)
				}
			}
			out = append(out, t)
		}
	}
	return out, warnings, nil
}

// lastManualActivity returns the date of the newest activity of an account
// that the sidecar did not import (its own imports have bank ids and are never
// duplicated), or "". It reads newest first and stops at the first match.
func lastManualActivity(ctx context.Context, c *wf.Client, accountID string, loc *time.Location) string {
	const pageSize, maxPages = 50, 20
	for page := range maxPages {
		resp, err := c.SearchActivities(ctx, wf.SearchRequest{Page: page, PageSize: pageSize, AccountIDFilter: []string{accountID},
			Sort: &wf.SortSpec{ID: "date", Desc: true}})
		if err != nil {
			return ""
		}
		for _, row := range resp.Data {
			if row.SourceSystem == nil || *row.SourceSystem != "ENABLE_BANKING" {
				if d := wf.LocalDay(row.Date, loc); d != "" {
					return d
				}
			}
		}
		if len(resp.Data) < pageSize {
			return ""
		}
	}
	return ""
}

// otherImporters names the other bank accounts whose imports are in the
// target: from the local ledgers, and from the Wealthfolio rows themselves
// (covers a lost database).
func (s *Server) otherImporters(ctx context.Context, acct db.BankAccount, target wfTarget) ([]string, error) {
	q := s.App.Store.Q
	all, err := q.ListBankAccounts(ctx)
	if err != nil {
		return nil, err
	}
	name := func(a db.BankAccount) string {
		if n := deref(a.DisplayName); n != "" {
			return n
		}
		return fmt.Sprintf("bank account %d", a.ID)
	}
	currency := func(a db.BankAccount) string {
		if strings.EqualFold(a.Currency, "XXX") {
			if m, err := q.GetMapping(ctx, a.ID); err == nil {
				return m.Currency
			}
			return strings.ToUpper(target.Currency)
		}
		return a.Currency
	}
	seen := map[string]bool{}
	var names []string
	add := func(n string) {
		if !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	byShort := map[string]db.BankAccount{}
	for _, a := range all {
		byShort[normalize.ShortAccount(normalize.AccountKey(a.IdentificationHash, currency(a)))] = a
		if a.ID != acct.ID && deref(a.LedgerWfAccountID) == target.AccountID {
			if n, err := q.CountLedgerEntries(ctx, a.ID); err == nil && n > 0 {
				add(name(a))
			}
		}
	}
	own := normalize.ShortAccount(normalize.AccountKey(acct.IdentificationHash, currency(acct)))
	s.wfMu.Lock()
	defer s.wfMu.Unlock()
	c := s.App.WFUI
	c.UseProfile(target.ProfileID)
	rows, err := c.SearchAll(ctx, wf.SearchRequest{AccountIDFilter: []string{target.AccountID}})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.SourceSystem == nil || *row.SourceSystem != "ENABLE_BANKING" || row.SourceRecordID == nil {
			continue
		}
		rest, ok := strings.CutPrefix(*row.SourceRecordID, "eb:")
		short, _, ok2 := strings.Cut(rest, ":")
		if !ok || !ok2 || short == own {
			continue
		}
		if a, known := byShort[short]; known {
			add(name(a))
		} else {
			add("another bank account (no longer known here)")
		}
	}
	return names, nil
}

// sharesSession reports whether two accounts are listed by one connection:
// then they are different accounts and can never be merged.
func sharesSession(a, b accountRow) bool {
	for _, x := range a.Sources {
		for _, y := range b.Sources {
			if x.SessionID == y.SessionID {
				return true
			}
		}
	}
	return false
}

// mergeAccount attaches a bank account that reappeared under a new identity
// to the known account it really is (DESIGN.md §5.1).
func (s *Server) mergeAccount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	into, err2 := strconv.ParseInt(r.PostFormValue("into"), 10, 64)
	if err != nil || err2 != nil {
		http.NotFound(w, r)
		return
	}
	old, err := s.App.Store.Q.GetBankAccount(ctx, into)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.App.Engine.MergeBankAccount(ctx, id, into); err != nil {
		redirectMsg(w, r, "/accounts", "err", "Could not merge: "+err.Error())
		return
	}
	redirectMsg(w, r, "/accounts", "msg", fmt.Sprintf("This connection is now attached to %s: its mapping and history are kept, "+
		"and nothing will be imported twice.", deref(old.DisplayName)))
}

func (s *Server) accountsPage(w http.ResponseWriter, r *http.Request) {
	s.renderAccounts(w, r, http.StatusOK, nil)
}

// renderAccounts renders the accounts page; form, when set, is shown on its
// account's card.
func (s *Server) renderAccounts(w http.ResponseWriter, r *http.Request, status int, form *mappingForm) {
	ctx := r.Context()
	rows, err := s.accountRows(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Accounts without history of their own can be "the same account as" an
	// imported one of the same currency.
	imported := map[int64]bool{}
	for _, row := range rows {
		if n, err := s.App.Store.Q.CountLedgerEntries(ctx, row.Account.ID); err == nil && n > 0 {
			imported[row.Account.ID] = true
		}
	}
	for i := range rows {
		if imported[rows[i].Account.ID] {
			continue
		}
		for _, other := range rows {
			if imported[other.Account.ID] && strings.EqualFold(other.Account.Currency, rows[i].Account.Currency) &&
				!sharesSession(rows[i], other) {
				rows[i].MergeInto = append(rows[i].MergeInto, other.Account)
			}
		}
	}
	targets, warnings, terr := s.wfTargets(ctx)
	if terr != nil {
		warnings = append(warnings, terr.Error())
	}
	saved, placed := flash(r, "msg"), false
	for i := range rows {
		if form != nil && form.AccountID == rows[i].Account.ID {
			rows[i].Form = form
		}
		if saved != "" && r.URL.Query().Get("acct") == strconv.FormatInt(rows[i].Account.ID, 10) {
			rows[i].Saved, placed = saved, true
		}
		for j, t := range targets {
			if (rows[i].Form != nil && rows[i].Form.Target == t.Value()) ||
				(rows[i].Form == nil && rows[i].Mapping != nil && rows[i].Mapping.WfAccountID == t.AccountID) {
				rows[i].Chosen = &targets[j]
			}
		}
		m := rows[i].Mapping
		if m == nil {
			continue
		}
		rows[i].MappedTo = m.WfAccountID + " (not found in Wealthfolio)"
		for _, t := range targets {
			if t.ProfileID == deref(m.WfProfileID) && t.AccountID == m.WfAccountID {
				rows[i].MappedTo = t.ProfileName + " / " + t.Name
				break
			}
		}
	}
	defaultStart := s.Now().In(s.App.Location).AddDate(0, 0, -89).Format(time.DateOnly)
	s.render(w, r, "accounts", status, pageData{Title: "Accounts", Nav: "accounts", FlashPlaced: placed, Data: map[string]any{
		"Rows": rows, "Targets": targets, "Warnings": warnings, "DefaultStart": defaultStart,
	}})
}

func (s *Server) saveMapping(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	q := s.App.Store.Q
	acct, err := q.GetBankAccount(ctx, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	form := mappingForm{AccountID: id, Target: r.PostFormValue("target"), Start: r.PostFormValue("start_date"),
		ImportPending: r.PostFormValue("import_pending") == "on", Enabled: r.PostFormValue("enabled") == "on",
	}
	// The checkbox sends "on"; a confirmation kept across a refusal names the
	// target and start date it was given for.
	co := r.PostFormValue("confirm_overlap")
	form.ConfirmOverlap = co == "on" || co == form.Target+"|"+form.Start
	refuse := func(msg, need string) {
		form.Error, form.Need = msg, need
		s.renderAccounts(w, r, http.StatusUnprocessableEntity, &form)
	}
	bad := func(msg string) { refuse(msg, "") }

	switch r.PostFormValue("action") {
	case "unmap":
		if err := q.DeleteMapping(ctx, id); err != nil {
			s.fail(w, r, err)
			return
		}
		redirectMsg(w, r, "/accounts", "msg", "Mapping removed. Its imported history is kept: it can only be mapped to the same Wealthfolio account again.")
		return
	case "forget":
		if err := s.App.Engine.ForgetAccount(ctx, id); err != nil {
			bad("Could not forget the history: " + err.Error())
			return
		}
		if err := q.DeleteMapping(ctx, id); err != nil {
			s.fail(w, r, err)
			return
		}
		redirectMsg(w, r, "/accounts", "msg", "Mapping removed and imported history forgotten. The activities stay in Wealthfolio; a new mapping starts with a first import.")
		return
	}

	targets, _, err := s.wfTargets(ctx)
	if err != nil {
		bad(err.Error())
		return
	}
	var target *wfTarget
	for i := range targets {
		if targets[i].Value() == r.PostFormValue("target") {
			target = &targets[i]
		}
	}
	if target == nil {
		bad("Choose an eligible Wealthfolio account (cash or credit card, not tracked by holdings).")
		return
	}
	if !strings.EqualFold(acct.Currency, "XXX") && !strings.EqualFold(acct.Currency, target.Currency) {
		bad(fmt.Sprintf("Currency mismatch: the bank account is in %s, the Wealthfolio account in %s.", acct.Currency, target.Currency))
		return
	}
	start := r.PostFormValue("start_date")
	if _, err := time.Parse(time.DateOnly, start); err != nil {
		bad("Invalid start date.")
		return
	}
	if target.LastActivity != "" && start <= target.LastActivity && !form.ConfirmOverlap {
		refuse(fmt.Sprintf("The start date overlaps existing Wealthfolio activities (last one on %s). Those have no bank id and would be duplicated. Pick %s or later, or confirm below.", target.LastActivity, target.SuggestedStart), "overlap")
		return
	}
	// Another bank account's imports in the target: it may be this very
	// account under an earlier identity (re-authorisation), and mapping it
	// would import its whole history a second time (DESIGN.md §5.1).
	if r.PostFormValue("allow_shared") != "on" {
		names, err := s.otherImporters(ctx, acct, *target)
		if err != nil {
			bad("Could not check the Wealthfolio account: " + err.Error())
			return
		}
		if len(names) > 0 {
			refuse(fmt.Sprintf("This Wealthfolio account already holds activities imported for %s. If it is the same bank account "+
				"(for example after re-authorising the bank), use \"Same account as …\" below instead of mapping it. "+
				"Confirm below only if they really are different accounts.", strings.Join(names, ", ")), "shared")
			return
		}
	}
	// Under the run lease: a sync must never see the mapping change mid-run.
	errMoved := errors.New("This bank account was already imported into another Wealthfolio account. Map it back, or remove the mapping with \"forget imported history\" first.")
	err = s.App.Engine.WithLease(ctx, func(ctx context.Context) error {
		// A ledger belongs to one Wealthfolio account, mapped or not.
		if n, err := q.CountLedgerEntries(ctx, id); err != nil {
			return err
		} else if n > 0 {
			owner := deref(acct.LedgerWfAccountID)
			if owner == "" { // older databases: the current mapping owns it
				if existing, err := q.GetMapping(ctx, id); err == nil {
					owner = existing.WfAccountID
				}
			}
			if owner != "" && owner != target.AccountID {
				return errMoved
			}
		}
		profile := target.ProfileID
		return q.UpsertMapping(ctx, db.UpsertMappingParams{
			BankAccountID: id, WfProfileID: &profile, WfAccountID: target.AccountID, WfAccountType: target.Type,
			Currency: strings.ToUpper(target.Currency), StartDate: start,
			ImportPending: boolInt(r.PostFormValue("import_pending") == "on"), Enabled: boolInt(r.PostFormValue("enabled") == "on"),
			Now: s.Now().UTC().Format(time.RFC3339),
		})
	})
	switch {
	case errors.Is(err, syncer.ErrAlreadyRunning):
		bad("A sync is running; save the mapping again in a moment.")
		return
	case errors.Is(err, errMoved):
		bad(errMoved.Error())
		return
	case err != nil:
		s.fail(w, r, err)
		return
	}
	msg := fmt.Sprintf("Mapped to %s / %s.", target.ProfileName, target.Name)
	needsImport := true
	if m, err := q.GetMapping(ctx, id); err == nil && m.BackfillDoneAt != nil {
		needsImport = false
	}
	// A fresh ledger for an account that may already hold our activities
	// (e.g. after losing the database): rebuild it from Wealthfolio first.
	if entries, err := q.ListLedgerEntries(ctx, id); err == nil && len(entries) == 0 {
		msg += rebuildNote(s.App.Engine.RebuildLedger(ctx, id))
	}
	if needsImport {
		msg += " Next: preview the first import."
	}
	redirectMsg(w, r, fmt.Sprintf("/accounts?acct=%d#acct-%d", id, id), "msg", msg)
}

// rebuildNote describes the ledger rebuild run after saving a mapping, for
// the confirmation message.
func rebuildNote(res *syncer.RebuildResult, err error) string {
	switch {
	case err != nil:
		return " Previously imported activities could not be recovered from Wealthfolio (" + err.Error() +
			"); use Advanced → Rebuild records from Wealthfolio before the first import."
	case res.Added > 0:
		return fmt.Sprintf(" Recovered %d previously imported activit(ies) from Wealthfolio.", res.Added)
	}
	return ""
}

func (s *Server) rebuildLedger(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	res, err := s.App.Engine.RebuildLedger(r.Context(), id)
	if err != nil {
		redirectMsg(w, r, "/accounts", "err", "Rebuild failed: "+err.Error())
		return
	}
	redirectMsg(w, r, "/accounts", "msg", fmt.Sprintf("Found %d imported activit(ies) in Wealthfolio; restored %d ledger entr(ies) and %d alias(es).", res.Found, res.Added, res.Aliases))
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// --- sync now (attended, DESIGN.md §6.4) ---------------------------------------------------

func (s *Server) syncNow(w http.ResponseWriter, r *http.Request) {
	if !s.syncMu.TryLock() {
		redirectMsg(w, r, "/runs", "err", "A sync is already running.")
		return
	}
	defer s.syncMu.Unlock()
	trig := syncer.Trigger{Name: "manual", PSU: s.psuHeaders(r), SkipPreview: r.PostFormValue("skip_preview") == "on"}
	if v := r.PostFormValue("account"); v != "" {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil {
			trig.Only = []int64{id}
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Minute)
	defer cancel()
	rep, err := s.App.Engine.Run(ctx, trig)
	s.App.Notifier.AfterRun(ctx, rep)
	switch {
	case errors.Is(err, syncer.ErrAlreadyRunning):
		redirectMsg(w, r, "/runs", "err", "A sync is already running.")
	case err != nil:
		redirectMsg(w, r, "/runs", "err", "Sync failed: "+err.Error())
	default:
		redirectMsg(w, r, fmt.Sprintf("/runs#run-%d", rep.RunID), "msg", syncMessage(rep))
	}
}

func (s *Server) runsPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "runs", http.StatusOK, pageData{Title: "Runs", Nav: "runs", Data: map[string]any{
		"Runs": s.recentRuns(r.Context(), 30), "Names": s.accountNames(r.Context()),
	}})
}

// accountNames names each bank account as the account pages do.
func (s *Server) accountNames(ctx context.Context) map[int64]string {
	rows, _ := s.accountRows(ctx)
	out := make(map[int64]string, len(rows))
	for _, row := range rows {
		out[row.Account.ID] = row.Label()
	}
	return out
}

// --- issues -------------------------------------------------------------------------------

type issueRow struct {
	Issue      db.Issue
	Detail     map[string]string
	Entry      *db.LedgerEntry
	Actions    []string // resolution actions available
	Candidates []db.LedgerEntry
	Moved      []db.LedgerEntry // imported rows the bank may have moved to this one's day
	Decision   bool             // the user has a choice to make, not just information
	Account    string           // the bank account's name, if the issue concerns one
}

var issueTitles = map[string]string{
	"invalid":      "Cannot be imported",
	"ambiguous":    "Which pending transaction is this?",
	"changed":      "The bank changed an imported transaction",
	"economics":    "You edited this activity; the bank's version differs",
	"pending_kept": "Pending transaction kept",
	"conflict":     "Duplicate key elsewhere",
	"balance_gap":  "Balance gap changed",

	"mapping_invalid":        "The Wealthfolio account cannot receive activities",
	syncer.IssueVanishGuard:  "Imported activities vanished from Wealthfolio",
	syncer.IssueTransferLink: "A transfer could not be linked",
	syncer.IssueLookalike:    "Already imported under another id?",
	syncer.IssueRedate:       "Moved by the bank to another day?",
	syncer.IssueBreaker:      "Possible duplicates held back",
	"deep_read_due":          "Weekly re-read needs a Sync now",
	"psu_rejected":           "The bank rejected user-presence headers",
	"history_short":          "The bank returned less history than asked",
	syncer.IssueHistoryEmpty: "The first import returned nothing",
	"gap_possible":           "Transactions may be missing",
	"no_direction":           "Transactions without a direction",
	"skipped_rows":           "Transactions that could not be imported",
	"pending_stale":          "Pending for too long",
	syncer.IssueWriteRefused: "A change was not written, to keep what you set",
	syncer.IssueWFUnverified: "Wealthfolio version not verified with the sidecar",
}

func (s *Server) issuesPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := s.App.Store.Q
	issues, err := q.ListOpenIssues(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	names := s.accountNames(ctx)
	rows := make([]issueRow, 0, len(issues))
	for _, is := range issues {
		row := issueRow{Issue: is}
		if is.BankAccountID != nil {
			row.Account = names[*is.BankAccountID]
			if row.Account == "" {
				row.Account = "a removed account"
			}
		}
		if is.DetailJson != nil {
			_ = json.Unmarshal([]byte(*is.DetailJson), &row.Detail)
		}
		if is.LedgerEntryID != nil {
			if en, err := q.GetLedgerEntry(ctx, *is.LedgerEntryID); err == nil {
				row.Entry = &en
				row.Actions = resolutionActions(is.Kind, en)
				switch {
				case is.Kind == syncer.IssueRedate:
					for _, t := range strings.Split(row.Detail["targets"], ",") {
						if tid, err := strconv.ParseInt(t, 10, 64); err == nil {
							if te, err := q.GetLedgerEntry(ctx, tid); err == nil {
								row.Moved = append(row.Moved, te)
							}
						}
					}
				case is.Kind != syncer.IssueLookalike && en.State == syncer.StateConflict && en.WfActivityID == nil:
					row.Candidates, _ = s.App.Engine.MatchCandidates(ctx, en.ID)
				}
			}
		}
		row.Decision = len(row.Actions) > 0 || len(row.Candidates) > 0 || len(row.Moved) > 0 || confirmLabels[is.Kind] != ""
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Decision && !rows[j].Decision })
	decisions := 0
	for _, row := range rows {
		if row.Decision {
			decisions++
		}
	}
	s.render(w, r, "issues", http.StatusOK, pageData{Title: "Issues", Nav: "issues", Data: map[string]any{
		"Rows": rows, "Titles": issueTitles, "Confirm": confirmLabels,
		"Decisions": decisions, "Info": len(rows) - decisions}})
}

// confirmLabels are the confirmation buttons of account-level issues.
var confirmLabels = map[string]string{
	syncer.IssueVanishGuard:  "Yes, I deleted them",
	syncer.IssueBreaker:      "Import anyway",
	syncer.IssueHistoryEmpty: "The account has no transactions",
}

func resolutionActions(kind string, en db.LedgerEntry) []string {
	switch {
	case kind == syncer.IssueLookalike && en.State == syncer.StateConflict && en.WfActivityID == nil:
		return []string{syncer.ResolveSame, syncer.ResolveCreate}
	case (kind == "pending_stale" || kind == "pending_kept") && en.Status == "PENDING" &&
		(en.State == syncer.StateWritten || en.State == syncer.StateConfirmed):
		if kind == "pending_kept" {
			return []string{syncer.ResolveVoidPending} // already kept
		}
		return []string{syncer.ResolveVoidPending, syncer.ResolveKeepPending}
	case en.State == syncer.StateConflict && en.WfActivityID == nil:
		return []string{syncer.ResolveCreate, syncer.ResolveSkip} // plus match, shown with candidates
	case kind == syncer.IssueWriteRefused && en.State == syncer.StateConflict && en.WfActivityID != nil:
		return []string{syncer.ResolveAcceptRemoveSplits, syncer.ResolveKeep}
	case en.State == syncer.StateConflict:
		return []string{syncer.ResolveAccept, syncer.ResolveKeep}
	case en.State == syncer.StateInvalid || en.State == syncer.StateWriteFailed:
		return []string{syncer.ResolveSkip}
	}
	return nil
}

func (s *Server) resolveIssue(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	is, err := s.App.Store.Q.GetIssue(ctx, id)
	if err != nil || is.LedgerEntryID == nil {
		redirectMsg(w, r, "/issues", "err", "This issue cannot be resolved automatically; acknowledge it instead.")
		return
	}
	target, _ := strconv.ParseInt(r.PostFormValue("target"), 10, 64)
	if err := s.App.Engine.Resolve(ctx, *is.LedgerEntryID, r.PostFormValue("action"), target); err != nil {
		redirectMsg(w, r, "/issues", "err", err.Error())
		return
	}
	msg := resolvedTexts[r.PostFormValue("action")]
	if msg == "" {
		msg = "Done."
	}
	redirectMsg(w, r, "/issues", "msg", msg)
}

// confirmIssue answers an account-level issue ("yes, I deleted them").
func (s *Server) confirmIssue(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.App.Engine.ConfirmIssue(r.Context(), id); err != nil {
		redirectMsg(w, r, "/issues", "err", err.Error())
		return
	}
	redirectMsg(w, r, "/issues", "msg", "Confirmed. The next sync of this account applies it.")
}

func (s *Server) ackIssue(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.App.Store.Q.AcknowledgeIssue(r.Context(), db.AcknowledgeIssueParams{
		AcknowledgedAt: store.Str(s.Now().UTC().Format(time.RFC3339)), ID: id,
	}); err != nil {
		s.fail(w, r, err)
		return
	}
	redirectMsg(w, r, "/issues", "msg", "Issue acknowledged.")
}

func (s *Server) saveSign(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	sign := int64(1)
	if r.PostFormValue("sign") == "-1" {
		sign = -1
	}
	if err := s.App.Store.Q.SetBalanceSign(r.Context(), db.SetBalanceSignParams{BalanceSign: sign, BankAccountID: id}); err != nil {
		s.fail(w, r, err)
		return
	}
	redirectMsg(w, r, "/accounts", "msg", "Saved. The next sync compares balances with this convention.")
}

// --- first-import preview (DESIGN.md §10.2) ------------------------------------------------

type storedPreview struct {
	BankAccountID int64
	Name          string
	Currency      string
	Preview       *syncer.Preview
	Prefetch      *syncer.Prefetch // the bank response, imported as is (no second bank call)
	Created       time.Time
}

const previewTTL = 30 * time.Minute

func (s *Server) putPreview(p *storedPreview) string {
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	if s.previews == nil {
		s.previews = map[string]*storedPreview{}
	}
	for k, v := range s.previews {
		if s.Now().Sub(v.Created) > previewTTL {
			delete(s.previews, k)
		}
	}
	token := randomToken()
	s.previews[token] = p
	return token
}

func (s *Server) dropPreview(token string) {
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	delete(s.previews, token)
}

func (s *Server) getPreview(token string) *storedPreview {
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	p := s.previews[token]
	if p == nil || s.Now().Sub(p.Created) > previewTTL {
		return nil
	}
	return p
}

func (s *Server) previewRun(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PostFormValue("account"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !s.syncMu.TryLock() {
		redirectMsg(w, r, "/", "err", "A sync is already running.")
		return
	}
	defer s.syncMu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Minute)
	defer cancel()
	rep, err := s.App.Engine.Run(ctx, syncer.Trigger{Name: "preview", PSU: s.psuHeaders(r), Only: []int64{id}, DryRun: true})
	if err != nil {
		redirectMsg(w, r, "/", "err", "Preview failed: "+err.Error())
		return
	}
	if len(rep.Accounts) != 1 || rep.Accounts[0].Preview == nil {
		msg := "Preview unavailable."
		if len(rep.Accounts) == 1 {
			a := rep.Accounts[0]
			msg = fmt.Sprintf("Preview unavailable (%s %s): %s", a.Status, a.Reason, a.Error)
		}
		redirectMsg(w, r, "/", "err", msg)
		return
	}
	acct, _ := s.App.Store.Q.GetBankAccount(ctx, id)
	m, _ := s.App.Store.Q.GetMapping(ctx, id)
	token := s.putPreview(&storedPreview{BankAccountID: id, Name: deref(acct.DisplayName), Currency: m.Currency,
		Preview: rep.Accounts[0].Preview, Prefetch: rep.Accounts[0].Prefetch, Created: s.Now()})
	http.Redirect(w, r, "/preview/"+token, http.StatusSeeOther)
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (s *Server) previewPage(w http.ResponseWriter, r *http.Request) {
	p := s.getPreview(r.PathValue("token"))
	if p == nil {
		redirectMsg(w, r, "/", "err", "This preview expired; run it again.")
		return
	}
	overlaps, suggested := 0, 0
	for _, c := range p.Preview.Creates {
		if len(c.Overlaps) > 0 {
			overlaps++
		}
		if c.Suggested {
			suggested++
		}
	}
	s.render(w, r, "preview", http.StatusOK, pageData{Title: "Preview", Nav: "dashboard", Data: map[string]any{
		"P": p, "Token": r.PathValue("token"), "Overlaps": overlaps, "Suggested": suggested,
		"ToImport": len(p.Preview.Creates) - suggested}})
}

// importTrigger is the run that imports a preview's fetch.
func importTrigger(p *storedPreview, form url.Values, psu eb.PSUHeaders, exclude []normalize.Record) syncer.Trigger {
	return syncer.Trigger{Name: "manual", PSU: psu, Only: []int64{p.BankAccountID}, Prefetched: p.Prefetch, Exclude: exclude,
		OpeningDeposit: form.Get("opening") == "1"}
}

// previewImport excludes the selected rows, then imports the preview's fetch
// (the bank is not called again).
func (s *Server) previewImport(w http.ResponseWriter, r *http.Request) {
	p := s.getPreview(r.PathValue("token"))
	if p == nil {
		redirectMsg(w, r, "/", "err", "This preview expired; run it again.")
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	selected := map[string]bool{}
	for _, id := range r.PostForm["exclude"] {
		selected[id] = true
	}
	var recs []normalize.Record
	for _, c := range p.Preview.Creates {
		if selected[c.Record.ID] {
			recs = append(recs, c.Record)
		}
	}
	if !s.syncMu.TryLock() {
		redirectMsg(w, r, "/", "err", "A sync is already running.")
		return
	}
	defer s.syncMu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Minute)
	defer cancel()
	// Exclusions are recorded by the engine only once it accepts the preview.
	n := len(recs)
	rep, err := s.App.Engine.Run(ctx, importTrigger(p, r.PostForm, s.psuHeaders(r), recs))
	s.App.Notifier.AfterRun(ctx, rep)
	s.dropPreview(r.PathValue("token"))
	if err != nil {
		redirectMsg(w, r, "/runs", "err", "Import failed: "+err.Error())
		return
	}
	key, msg := importMessage(rep, n, p.Currency)
	redirectMsg(w, r, fmt.Sprintf("/runs#run-%d", rep.RunID), key, msg)
}

func (s *Server) testNotification(w http.ResponseWriter, r *http.Request) {
	if !s.App.Notifier.Enabled() {
		redirectMsg(w, r, "/settings#section-notifications", "err", "Notifications are not set up yet. Add a destination below.")
		return
	}
	sent, err := s.App.Notifier.Notify(r.Context(), "", "Test notification", "Notifications from the Wealthfolio bank sync work.")
	switch {
	case err != nil:
		redirectMsg(w, r, "/settings#section-notifications", "err", "Some notifications failed: "+err.Error())
	case sent:
		redirectMsg(w, r, "/settings#section-notifications", "msg", "Test notification sent.")
	default:
		redirectMsg(w, r, "/settings#section-notifications", "err", "The test notification was not sent.")
	}
}
