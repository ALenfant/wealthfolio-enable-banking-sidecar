// Package wffake is an in-memory Wealthfolio server for tests. It follows the
// behaviours pinned by internal/wealthfolio/wfcontract, and its own tests run
// those scenarios against it, so it stays faithful to the real server: PUT
// clears omitted notes and keeps other omitted fields, every write moves
// updatedAt and sets isUserModified, an amount, type or account change
// deletes splits, writing one side of a linked transfer writes the other,
// categories, splits and event tags live outside the activity, split reviews
// make writes conditional, and a delete removes the whole linked group.
package wffake

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// Activity is a stored activity.
type Activity struct {
	ID, AccountID, Type, Status, Date, Currency  string
	Amount                                       *string
	Notes                                        *string
	Metadata                                     map[string]any
	IdempotencyKey, SourceRecordID, SourceSystem *string
	SourceGroupID                                *string
	Subtype                                      *string
	NeedsReview, IsUserModified                  bool
	CreatedAt, UpdatedAt                         string
	// Extra holds fields a newer Wealthfolio might add; PUT keeps them.
	Extra map[string]any
}

// Assignment is a category assignment.
type Assignment struct {
	ID, TaxonomyID, CategoryID, Source, CreatedAt string
}

// Mutation is one write request the server received.
type Mutation struct {
	Method, Path string
	Body         json.RawMessage
}

// Account is a Wealthfolio account.
type Account struct {
	wf.Account
}

// Server is the fake. Lock Mu to read or change its exported fields while a
// test runs requests.
type Server struct {
	Mu sync.Mutex

	// Counters.
	Creates, Updates, Deletes, Converts int
	// Failures to simulate.
	FailPut     bool   // updates fail with HTTP 500
	FailPost    bool   // creates fail with HTTP 500
	FailConvert bool   // conversions are refused
	FailMessage string // the refusal's message
	FailGet     bool   // reading one activity by id fails with HTTP 500
	// DropNextResponse applies the next write, then closes the connection
	// without answering, as a cut network does.
	DropNextResponse bool
	// DropNextRequest closes the connection on the next write without
	// applying it, as a request lost on the way does.
	DropNextRequest bool
	// BeforeApply runs, without the lock, before each write is applied, with
	// the ids it writes: a test can edit them as a user would in between.
	BeforeApply func(op string, ids []string)
	// AfterApply runs, with the lock held, right after a write is applied:
	// a test can make the server change more than it was asked to.
	AfterApply func(op string, ids []string)
	Version    string // reported by /app/info (default 3.13.1)

	acts        map[string]*Activity
	keys        map[string]string // idempotency key → id
	accounts    []*Account
	archived    map[string]bool
	assignments map[string][]Assignment
	splits      map[string][]map[string]any
	events      map[string]string // activity → event
	rules       []map[string]any
	spending    struct {
		Enabled             bool     `json:"enabled"`
		AccountIDs          []string `json:"accountIds"`
		ExcludedCategoryIDs []string `json:"excludedCategoryIds"`
	}
	n       int
	clock   time.Time
	last    string
	collide bool
	log     []Mutation
	lastIDs []string
}

// New returns a fake with the accounts wf-cash, wf-cash2, wf-cash3 (EUR cash)
// and wf-card (EUR credit card).
func New() *Server {
	f := &Server{acts: map[string]*Activity{}, keys: map[string]string{}, archived: map[string]bool{},
		assignments: map[string][]Assignment{}, splits: map[string][]map[string]any{}, events: map[string]string{},
		clock: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	f.spending.AccountIDs, f.spending.ExcludedCategoryIDs = []string{}, []string{}
	for _, a := range []wf.Account{
		{ID: "wf-cash", Name: "Cash", AccountType: wf.AccountTypeCash},
		{ID: "wf-cash2", Name: "Cash 2", AccountType: wf.AccountTypeCash},
		{ID: "wf-cash3", Name: "Cash 3", AccountType: wf.AccountTypeCash},
		{ID: "wf-card", Name: "Card", AccountType: wf.AccountTypeCreditCard},
	} {
		a.Currency, a.IsActive, a.TrackingMode = "EUR", true, "TRANSACTIONS"
		f.accounts = append(f.accounts, &Account{a})
	}
	return f
}

// tick returns the next updatedAt: increasing, sub-second, like Wealthfolio's.
func (f *Server) tick() string {
	f.clock = f.clock.Add(1234567 * time.Nanosecond)
	f.last = f.clock.Format(time.RFC3339Nano)
	return f.last
}

// CollideNext makes the next write keep the updatedAt of each row it
// writes, as a write in the same instant as the row's last write would.
func (f *Server) CollideNext() {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.collide = true
}

// Mutations returns the write requests received so far.
func (f *Server) Mutations() []Mutation {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return append([]Mutation(nil), f.log...)
}

func (f *Server) account(id string) *Account {
	for _, a := range f.accounts {
		if a.ID == id {
			return a
		}
	}
	return nil
}

func (f *Server) inSpending(accountID string) bool {
	if !f.spending.Enabled {
		return false
	}
	for _, id := range f.spending.AccountIDs {
		if id == accountID {
			return true
		}
	}
	return false
}

func dateOf(s string) string {
	if len(s) == 10 {
		return s + "T00:00:00+00:00"
	}
	return s
}

func str(v any) *string {
	if s, ok := v.(string); ok {
		return &s
	}
	return nil
}

func deref(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// row is the activity as /activities/search returns it.
func (f *Server) row(a *Activity) map[string]any {
	acc := f.account(a.AccountID)
	name, ccy := "", a.Currency
	if acc != nil {
		name, ccy = acc.Name, acc.Currency
	}
	r := map[string]any{
		"id": a.ID, "accountId": a.AccountID, "accountName": name, "accountCurrency": ccy, "activityType": a.Type,
		"status": a.Status, "date": a.Date, "amount": deref(a.Amount), "currency": a.Currency, "comment": deref(a.Notes),
		"metadata": a.Metadata, "idempotencyKey": deref(a.IdempotencyKey), "sourceRecordId": deref(a.SourceRecordID),
		"sourceSystem": deref(a.SourceSystem), "sourceGroupId": deref(a.SourceGroupID), "subtype": deref(a.Subtype),
		"needsReview": a.NeedsReview, "isUserModified": a.IsUserModified, "createdAt": a.CreatedAt, "updatedAt": a.UpdatedAt,
		"assetId": "$CASH-" + a.Currency, "assetSymbol": "$CASH-" + a.Currency, "assetPricingMode": "MANUAL",
		"assetName": nil, "assetQuoteCcy": nil, "assetContractMultiplier": nil, "exchangeMic": nil, "instrumentType": nil,
		"cashBalance": nil, "cashBalanceCurrency": nil, "cashBalanceScope": nil,
		"fee": nil, "fxRate": nil, "quantity": nil, "tax": nil, "unitPrice": nil, "importRunId": nil,
	}
	for k, v := range a.Extra {
		r[k] = v
	}
	return r
}

// model is the activity as create, update and convert return it.
func (f *Server) model(a *Activity) map[string]any {
	r := map[string]any{
		"id": a.ID, "accountId": a.AccountID, "activityType": a.Type, "activityTypeOverride": nil, "status": a.Status,
		"activityDate": a.Date, "amount": deref(a.Amount), "currency": a.Currency, "notes": deref(a.Notes),
		"metadata": a.Metadata, "idempotencyKey": deref(a.IdempotencyKey), "sourceRecordId": deref(a.SourceRecordID),
		"sourceSystem": deref(a.SourceSystem), "sourceGroupId": deref(a.SourceGroupID), "sourceType": nil,
		"subtype": deref(a.Subtype), "needsReview": a.NeedsReview, "isUserModified": a.IsUserModified,
		"createdAt": a.CreatedAt, "updatedAt": a.UpdatedAt, "assetId": nil, "fee": nil, "fxRate": nil,
		"quantity": nil, "tax": nil, "unitPrice": nil, "importRunId": nil,
	}
	for k, v := range a.Extra {
		r[k] = v
	}
	return r
}

func (f *Server) cashItem(a *Activity) map[string]any {
	r := f.model(a)
	as := []map[string]any{}
	for _, x := range f.assignments[a.ID] {
		as = append(as, f.assignmentJSON(a.ID, x))
	}
	sp := f.splits[a.ID]
	if sp == nil {
		sp = []map[string]any{}
	}
	amt, _ := decimal.NewFromString(fmt.Sprint(deref(a.Amount)))
	net, _ := amt.Float64()
	bucket := "income"
	if a.Type == wf.TypeWithdrawal || a.Type == wf.TypeTransferOut {
		bucket, net = "spending", -net
	}
	r["assignments"], r["splits"], r["cashFlowBucket"], r["netAmount"], r["visibleSpendingAmount"] = as, sp, bucket, net, 0.0
	if ev, ok := f.events[a.ID]; ok {
		r["eventId"] = ev
	}
	return r
}

func (f *Server) assignmentJSON(activityID string, x Assignment) map[string]any {
	return map[string]any{"id": x.ID, "activityId": activityID, "taxonomyId": x.TaxonomyID, "categoryId": x.CategoryID,
		"source": x.Source, "weight": 10000, "createdAt": x.CreatedAt, "updatedAt": x.CreatedAt}
}

// fingerprint covers the stored activity, its splits and its assignments,
// as a split review does.
func (f *Server) fingerprint(a *Activity) string {
	b, _ := json.Marshal([]any{f.model(a), f.splits[a.ID], f.assignments[a.ID]})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// invalidates reports whether an update changes what splits depend on: the
// account, the type, the subtype or the amount text.
func invalidates(a *Activity, accountID, typ string, amount *string) bool {
	return accountID != a.AccountID || typ != a.Type || (amount != nil && (a.Amount == nil || *amount != *a.Amount))
}

func (f *Server) effect(a *Activity, accountID, typ string, amount *string) map[string]any {
	return f.effectOf(a, invalidates(a, accountID, typ, amount))
}

func (f *Server) effectOf(a *Activity, inv bool) map[string]any {
	removed := 0
	if inv {
		removed = len(f.splits[a.ID])
	}
	return map[string]any{"activityId": a.ID, "removedSplits": removed, "fingerprint": f.fingerprint(a),
		"hasRetainedCategoryAssignment": inv && len(f.splits[a.ID]) > 0 && len(f.assignments[a.ID]) > 0}
}

// effects is what a PUT body would do to the splits of the activity and, for
// one side of a linked transfer, of the other side, which a changed amount
// reaches too.
func (f *Server) effects(a *Activity, body map[string]any) []map[string]any {
	acc, _ := body["accountId"].(string)
	typ, _ := body["activityType"].(string)
	amount := str(body["amount"])
	out := []map[string]any{f.effect(a, acc, typ, amount)}
	if o := f.counterpart(a); o != nil {
		out = append(out, f.effectOf(o, amount != nil && (a.Amount == nil || !decimalEq(*amount, *a.Amount))))
	}
	return out
}

func decimalEq(a, b string) bool {
	x, err1 := decimal.NewFromString(a)
	y, err2 := decimal.NewFromString(b)
	return err1 == nil && err2 == nil && x.Equal(y)
}

// reviewed checks a split review as Wealthfolio does for each row a write
// changes: exactly one entry for the row, equal to the effect the write has.
func reviewed(review any, current []map[string]any) bool {
	list, ok := review.([]any)
	if !ok {
		return false
	}
	for _, cur := range current {
		match, equal := 0, false
		for _, e := range list {
			m, _ := e.(map[string]any)
			if m["activityId"] != cur["activityId"] {
				continue
			}
			match++
			equal = m["fingerprint"] == cur["fingerprint"] && fmt.Sprint(m["removedSplits"]) == fmt.Sprint(cur["removedSplits"]) &&
				m["hasRetainedCategoryAssignment"] == cur["hasRetainedCategoryAssignment"]
		}
		if match != 1 || !equal {
			return false
		}
	}
	return true
}

func (f *Server) counterpart(a *Activity) *Activity {
	if a.SourceGroupID == nil {
		return nil
	}
	for _, o := range f.acts {
		if o.ID != a.ID && o.SourceGroupID != nil && *o.SourceGroupID == *a.SourceGroupID {
			return o
		}
	}
	return nil
}

// update applies a PUT body (or a user edit) to an activity.
func (f *Server) update(a *Activity, body map[string]any) {
	accountID, _ := body["accountId"].(string)
	typ, _ := body["activityType"].(string)
	amount := str(body["amount"])
	if invalidates(a, accountID, typ, amount) {
		delete(f.splits, a.ID)
	}
	oldStatus, oldAmount, oldReview := a.Status, a.Amount, a.NeedsReview
	a.AccountID, a.Type, a.Currency = accountID, typ, fmt.Sprint(body["currency"])
	a.Date = dateOf(fmt.Sprint(body["activityDate"]))
	notes := str(body["notes"])
	if notes == nil {
		notes = str(body["comment"])
	}
	a.Notes = notes // omitted notes are cleared
	if s, ok := body["status"].(string); ok && s != "" {
		a.Status = s
	}
	if amount != nil {
		a.Amount = amount
	}
	if v, ok := body["needsReview"].(bool); ok {
		a.NeedsReview = v
	}
	if v, ok := body["subtype"]; ok {
		a.Subtype = str(v)
	}
	if m, ok := body["metadata"].(string); ok && m != "" {
		var patch map[string]any
		_ = json.Unmarshal([]byte(m), &patch)
		if a.Metadata == nil {
			a.Metadata = map[string]any{}
		}
		for k, v := range patch {
			a.Metadata[k] = v
		}
	}
	collide := f.collide
	f.collide = false
	stamp := func(x *Activity) {
		if !collide {
			x.UpdatedAt = f.tick()
		}
		x.IsUserModified = true
	}
	stamp(a)
	if o := f.counterpart(a); o != nil {
		// Writing one side of a linked transfer writes the other: status and
		// review transitions and amount changes travel; when either side
		// comes from a bank, the other keeps its own date and notes.
		if a.Status != oldStatus {
			o.Status = a.Status
		}
		if a.NeedsReview != oldReview {
			o.NeedsReview = a.NeedsReview
		}
		if a.Amount != nil && (oldAmount == nil || !decimalEq(*a.Amount, *oldAmount)) {
			o.Amount = a.Amount
			delete(f.splits, o.ID)
		}
		if a.SourceRecordID == nil && o.SourceRecordID == nil {
			o.Date, o.Notes = a.Date, a.Notes
		}
		stamp(o)
	}
}

// deleteGroup deletes an activity and every activity of its linked group.
func (f *Server) deleteGroup(a *Activity) {
	ids := []string{a.ID}
	if a.SourceGroupID != nil {
		for _, o := range f.acts {
			if o.ID != a.ID && o.SourceGroupID != nil && *o.SourceGroupID == *a.SourceGroupID {
				ids = append(ids, o.ID)
			}
		}
	}
	for _, id := range ids {
		if x := f.acts[id]; x != nil && x.IdempotencyKey != nil {
			delete(f.keys, *x.IdempotencyKey)
		}
		delete(f.acts, id)
		delete(f.assignments, id)
		delete(f.splits, id)
		delete(f.events, id)
		f.Deletes++
	}
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	b, _ := json.Marshal(map[string]any{"code": status, "errorCode": code, "message": msg})
	_, _ = w.Write(b)
}

// ServeHTTP answers the API under /api/v1.
func (f *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	var body json.RawMessage
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	mutating := r.Method == http.MethodPut || r.Method == http.MethodDelete ||
		(r.Method == http.MethodPost && (path == "/activities" || path == "/activities/convert-to-transfer"))
	if mutating {
		var ids []string
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		for _, k := range []string{"id", "activityId", "counterpartActivityId"} {
			if s, ok := m[k].(string); ok {
				ids = append(ids, s)
			}
		}
		if id, ok := strings.CutPrefix(path, "/activities/"); ok && r.Method == http.MethodDelete {
			ids = append(ids, id)
		}
		f.Mu.Lock()
		hook := f.BeforeApply
		f.Mu.Unlock()
		if hook != nil && strings.HasPrefix(path, "/activities") {
			hook(r.Method+" "+path, ids)
		}
		f.Mu.Lock()
		f.lastIDs = ids
		f.Mu.Unlock()
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if mutating && f.DropNextRequest && strings.HasPrefix(path, "/activities") {
		f.DropNextRequest = false
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
	}
	if mutating {
		f.log = append(f.log, Mutation{Method: r.Method, Path: path, Body: body})
	}
	rec := &recorder{header: http.Header{}}
	f.serve(rec, r, path, body)
	if mutating && f.AfterApply != nil && rec.status/100 == 2 {
		f.AfterApply(r.Method+" "+path, f.lastIDs)
	}
	if mutating && f.DropNextResponse && strings.HasPrefix(path, "/activities") && rec.status/100 == 2 {
		f.DropNextResponse = false
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
	}
	for k, v := range rec.header {
		w.Header()[k] = v
	}
	if rec.status != 0 {
		w.WriteHeader(rec.status)
	}
	_, _ = w.Write(rec.body)
}

type recorder struct {
	header http.Header
	status int
	body   []byte
}

func (r *recorder) Header() http.Header { return r.header }
func (r *recorder) WriteHeader(s int) {
	if r.status == 0 {
		r.status = s
	}
}
func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = 200
	}
	r.body = append(r.body, b...)
	return len(b), nil
}

func (f *Server) serve(w http.ResponseWriter, r *http.Request, path string, body json.RawMessage) {
	write := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	switch {
	case path == "/auth/login":
		http.SetCookie(w, &http.Cookie{Name: "wf_session", Value: "tok", Path: "/api"})
		write(map[string]any{"authenticated": true})
	case path == "/app/info":
		v := f.Version
		if v == "" {
			v = "3.13.1"
		}
		write(wf.AppInfo{Version: v})
	case path == "/profiles/get_profile_state":
		write(wf.ProfileState{Profiles: []wf.Profile{{ID: "p1", Name: "Main"}}})
	case path == "/profiles/unlock_profile":
		write(wf.ProfileSession{ProfileID: "p1", ScopeID: "s1"})
	case path == "/accounts" && r.Method == http.MethodPost:
		f.n++
		a := &Account{wf.Account{ID: fmt.Sprintf("acc%d", f.n), Name: fmt.Sprint(m["name"]), AccountType: fmt.Sprint(m["accountType"]),
			Currency: fmt.Sprint(m["currency"]), IsActive: true, TrackingMode: "TRANSACTIONS"}}
		f.accounts = append(f.accounts, a)
		write(a.Account)
	case path == "/accounts":
		var out []wf.Account
		for _, a := range f.accounts {
			x := a.Account
			x.IsArchived = f.archived[x.ID]
			if x.IsArchived && r.URL.Query().Get("includeArchived") != "true" {
				continue
			}
			out = append(out, x)
		}
		write(out)
	case path == "/activities/import/check-duplicates":
		var b map[string][]string
		_ = json.Unmarshal(body, &b)
		d := map[string]string{}
		for _, k := range b["idempotencyKeys"] {
			if id, ok := f.keys[k]; ok {
				d[k] = id
			}
		}
		write(map[string]any{"duplicates": d})
	case path == "/activities/search":
		f.search(w, body)
	case path == "/activities" && r.Method == http.MethodPost:
		f.create(w, m)
	case path == "/activities" && r.Method == http.MethodPut:
		if f.FailPut {
			writeErr(w, 500, "internal_error", "x")
			return
		}
		a := f.acts[fmt.Sprint(m["id"])]
		if a == nil {
			writeErr(w, 404, "NOT_FOUND", "activity not found")
			return
		}
		if rv, ok := m["splitReview"]; ok && !reviewed(rv, f.effects(a, m)) {
			writeErr(w, 400, "INVALID_ACTIVITY_DATA", "Activity or allocations changed; review this edit again")
			return
		}
		if a.SourceGroupID != nil && m["activityType"] != a.Type {
			writeErr(w, 400, "INVALID_ACTIVITY_DATA", "Unlink the transfer pair before changing its activity type")
			return
		}
		f.Updates++
		f.update(a, m)
		write(f.model(a))
	case path == "/activities/split-effects":
		var list []map[string]any
		_ = json.Unmarshal(body, &list)
		out := [][]map[string]any{}
		for _, u := range list {
			a := f.acts[fmt.Sprint(u["id"])]
			if a == nil {
				writeErr(w, 404, "NOT_FOUND", "activity not found")
				return
			}
			out = append(out, f.effects(a, u))
		}
		write(out)
	case path == "/activities/convert-to-transfer/split-effects", path == "/activities/convert-to-transfer":
		out, in := f.acts[fmt.Sprint(m["activityId"])], f.acts[fmt.Sprint(m["counterpartActivityId"])]
		if out == nil || in == nil || out.Type != wf.TypeWithdrawal || in.Type != wf.TypeDeposit ||
			(f.FailConvert && path == "/activities/convert-to-transfer") {
			msg := "The other side must be a cash flow in the opposite direction"
			if f.FailConvert {
				msg = f.FailMessage + "x"
			}
			writeErr(w, 400, "INVALID_ACTIVITY_DATA", msg)
			return
		}
		if path == "/activities/convert-to-transfer/split-effects" {
			write([]map[string]any{f.effect(out, out.AccountID, wf.TypeTransferOut, nil), f.effect(in, in.AccountID, wf.TypeTransferIn, nil)})
			return
		}
		if rv, ok := m["splitReview"]; ok && !reviewed(rv, []map[string]any{f.effect(out, out.AccountID, wf.TypeTransferOut, nil),
			f.effect(in, in.AccountID, wf.TypeTransferIn, nil)}) {
			writeErr(w, 400, "INVALID_ACTIVITY_DATA", "Activity or allocations changed; review this edit again")
			return
		}
		f.Converts++
		f.n++
		group := fmt.Sprintf("grp%d", f.n)
		for _, a := range []*Activity{out, in} {
			a.Type = map[string]string{wf.TypeWithdrawal: wf.TypeTransferOut, wf.TypeDeposit: wf.TypeTransferIn}[a.Type]
			g := group
			a.SourceGroupID = &g
			if a.Metadata == nil {
				a.Metadata = map[string]any{}
			}
			a.Metadata["flow"] = map[string]any{"is_external": false}
			a.UpdatedAt, a.IsUserModified = f.tick(), true
			delete(f.splits, a.ID)
			var kept []Assignment
			for _, x := range f.assignments[a.ID] {
				if x.TaxonomyID != "spending_categories" && x.TaxonomyID != "income_sources" {
					kept = append(kept, x)
				}
			}
			f.assignments[a.ID] = kept
		}
		write(map[string]any{"transferOut": f.model(out), "transferIn": f.model(in)})
	case strings.HasPrefix(path, "/activities/") && r.Method == http.MethodDelete:
		a := f.acts[strings.TrimPrefix(path, "/activities/")]
		if a == nil {
			writeErr(w, 404, "NOT_FOUND", "activity not found")
			return
		}
		res := f.model(a)
		f.deleteGroup(a)
		write(res)
	case path == "/spending/settings":
		if r.Method == http.MethodPut {
			if v, ok := m["enabled"].(bool); ok {
				f.spending.Enabled = v
			}
			if v, ok := m["accountIds"].([]any); ok {
				f.spending.AccountIDs = []string{}
				for _, x := range v {
					f.spending.AccountIDs = append(f.spending.AccountIDs, fmt.Sprint(x))
				}
			}
		}
		write(f.spending)
	case path == "/spending/cash-activities/search":
		f.cashSearch(w, m)
	case path == "/spending/events" && r.Method == http.MethodPost:
		f.n++
		write(map[string]any{"id": fmt.Sprintf("ev%d", f.n), "name": m["name"], "eventTypeId": m["eventTypeId"],
			"startDate": m["startDate"], "endDate": m["endDate"]})
	case path == "/spending/rules/upsert":
		f.rules = append(f.rules, m)
		write(m)
	case path == "/spending/rules/rerun":
		f.rerun()
		write(0)
	case strings.HasPrefix(path, "/spending/cash-activities/") && strings.HasSuffix(path, "/event"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/spending/cash-activities/"), "/event")
		a := f.acts[id]
		if a == nil || !f.inSpending(a.AccountID) {
			writeErr(w, 400, "invalid_input", "Check your input and try again.")
			return
		}
		if ev, ok := m["eventId"].(string); ok {
			f.events[id] = ev
		} else {
			delete(f.events, id)
		}
		write(f.model(a))
	case strings.HasPrefix(path, "/spending/activities/"):
		rest := strings.TrimPrefix(path, "/spending/activities/")
		id, what, _ := strings.Cut(rest, "/")
		a := f.acts[id]
		if a == nil || !f.inSpending(a.AccountID) {
			writeErr(w, 400, "invalid_input", "Check your input and try again.")
			return
		}
		switch {
		case what == "assignments" && r.Method == http.MethodGet:
			out := []map[string]any{}
			for _, x := range f.assignments[id] {
				out = append(out, f.assignmentJSON(id, x))
			}
			write(out)
		case what == "assignments" && r.Method == http.MethodPut:
			tax, cat := fmt.Sprint(m["taxonomyId"]), fmt.Sprint(m["categoryId"])
			if !taxonomyFits(a.Type, tax) {
				writeErr(w, 400, "invalid_input", "Check your input and try again.")
				return
			}
			x := f.assign(a, tax, cat, "manual")
			write(f.assignmentJSON(id, x))
		case what == "splits" && r.Method == http.MethodGet:
			out := f.splits[id]
			if out == nil {
				out = []map[string]any{}
			}
			write(out)
		case what == "splits" && r.Method == http.MethodPut:
			var list []map[string]any
			_ = json.Unmarshal(body, &list)
			f.setSplits(a, list)
			write(f.splits[id])
		case what == "splits" && r.Method == http.MethodDelete:
			delete(f.splits, id)
			write([]any{})
		default:
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

// taxonomyFits reports whether a cash-flow taxonomy can categorise an
// activity of this type: income for money in, spending for money out.
func taxonomyFits(typ, taxonomy string) bool {
	switch taxonomy {
	case "savings_categories":
		return true
	case "income_sources":
		return typ == wf.TypeDeposit || typ == wf.TypeCredit || typ == wf.TypeTransferIn
	case "spending_categories":
		return typ == wf.TypeWithdrawal || typ == wf.TypeTransferOut
	}
	return false
}

func (f *Server) assign(a *Activity, taxonomy, category, source string) Assignment {
	f.n++
	x := Assignment{ID: fmt.Sprintf("as%d", f.n), TaxonomyID: taxonomy, CategoryID: category, Source: source, CreatedAt: f.clock.Format(time.RFC3339Nano)}
	var kept []Assignment
	for _, o := range f.assignments[a.ID] {
		if o.TaxonomyID != taxonomy {
			kept = append(kept, o)
		}
	}
	f.assignments[a.ID] = append(kept, x)
	return x
}

func (f *Server) setSplits(a *Activity, list []map[string]any) {
	var out []map[string]any
	for i, s := range list {
		f.n++
		out = append(out, map[string]any{"id": fmt.Sprintf("sp%d", f.n), "activityId": a.ID, "taxonomyId": s["taxonomyId"],
			"categoryId": s["categoryId"], "amount": fmt.Sprint(s["amount"]), "note": nil, "sortOrder": i,
			"createdAt": f.clock.Format(time.RFC3339Nano), "updatedAt": f.clock.Format(time.RFC3339Nano)})
	}
	f.splits[a.ID] = out
	// Splits replace the activity's single category.
	var kept []Assignment
	for _, o := range f.assignments[a.ID] {
		if o.TaxonomyID != "spending_categories" && o.TaxonomyID != "income_sources" {
			kept = append(kept, o)
		}
	}
	f.assignments[a.ID] = kept
}

// rerun applies the rules to uncategorised activities of the Spending accounts.
func (f *Server) rerun() {
	for _, a := range f.acts {
		if !f.inSpending(a.AccountID) || len(f.assignments[a.ID]) > 0 || a.Notes == nil {
			continue
		}
		for _, rule := range f.rules {
			tax := fmt.Sprint(rule["taxonomyId"])
			if strings.Contains(strings.ToLower(*a.Notes), strings.ToLower(fmt.Sprint(rule["pattern"]))) && taxonomyFits(a.Type, tax) {
				f.assign(a, tax, fmt.Sprint(rule["categoryId"]), "rule")
				break
			}
		}
	}
}

func (f *Server) create(w http.ResponseWriter, m map[string]any) {
	key, _ := m["idempotencyKey"].(string)
	if _, dup := f.keys[key]; dup && key != "" {
		writeErr(w, 400, "internal_error", "x")
		return
	}
	if f.FailPost {
		writeErr(w, 500, "internal_error", "database is locked")
		return
	}
	acc := f.account(fmt.Sprint(m["accountId"]))
	if acc != nil && acc.AccountType == wf.AccountTypeCreditCard && m["activityType"] == wf.TypeDeposit {
		writeErr(w, 400, "VALIDATION", "DEPOSIT not allowed")
		return
	}
	f.n++
	f.Creates++
	now := f.tick()
	a := &Activity{ID: fmt.Sprintf("act%d", f.n), AccountID: fmt.Sprint(m["accountId"]), Type: fmt.Sprint(m["activityType"]),
		Status: "POSTED", Date: dateOf(fmt.Sprint(m["activityDate"])), Currency: fmt.Sprint(m["currency"]),
		Amount: str(m["amount"]), Notes: str(m["notes"]), SourceRecordID: str(m["sourceRecordId"]),
		SourceSystem: str(m["sourceSystem"]), CreatedAt: now, UpdatedAt: now, Metadata: map[string]any{}}
	if s, ok := m["status"].(string); ok && s != "" {
		a.Status = s
	}
	if v, ok := m["needsReview"].(bool); ok {
		a.NeedsReview = v
	}
	if md, ok := m["metadata"].(string); ok && md != "" {
		_ = json.Unmarshal([]byte(md), &a.Metadata)
	}
	if key != "" {
		k := key
		a.IdempotencyKey = &k
		f.keys[key] = a.ID
	}
	f.acts[a.ID] = a
	f.write(w, f.model(a))
}

func (f *Server) write(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *Server) search(w http.ResponseWriter, body json.RawMessage) {
	var req wf.SearchRequest
	_ = json.Unmarshal(body, &req)
	if f.FailGet && len(req.ActivityIDFilter) > 0 {
		writeErr(w, 500, "internal_error", "x")
		return
	}
	var acts []*Activity
	for _, a := range f.acts {
		if len(req.AccountIDFilter) > 0 && a.AccountID != req.AccountIDFilter[0] {
			continue
		}
		if f.archived[a.AccountID] { // Wealthfolio's search excludes archived accounts
			continue
		}
		if len(req.ActivityIDFilter) > 0 && a.ID != req.ActivityIDFilter[0] {
			continue
		}
		acts = append(acts, a)
	}
	sort.Slice(acts, func(i, j int) bool {
		if acts[i].Date != acts[j].Date {
			return acts[i].Date < acts[j].Date
		}
		return acts[i].ID < acts[j].ID
	})
	rows := make([]map[string]any, 0, len(acts))
	withBalances := req.IncludeCashBalances || req.DateTo != "" || (req.Sort != nil && req.Sort.Desc)
	bal := decimal.Zero
	for _, a := range acts {
		r := f.row(a)
		if withBalances {
			if a.Status == wf.StatusPosted && a.Amount != nil {
				amt := decimal.RequireFromString(*a.Amount)
				if a.Type == wf.TypeWithdrawal || a.Type == wf.TypeTransferOut {
					amt = amt.Neg()
				}
				bal = bal.Add(amt)
				r["cashBalance"], r["cashBalanceCurrency"], r["cashBalanceScope"] = bal.String(), a.Currency, "ROW"
			}
			if req.DateTo != "" && a.Date[:10] > req.DateTo {
				continue
			}
		}
		rows = append(rows, r)
	}
	if req.Sort != nil && req.Sort.Desc {
		for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
			rows[i], rows[j] = rows[j], rows[i]
		}
	}
	f.write(w, map[string]any{"data": rows, "meta": map[string]any{"totalRowCount": len(rows)}})
}

func (f *Server) cashSearch(w http.ResponseWriter, m map[string]any) {
	items := []map[string]any{}
	ids := map[string]bool{}
	if v, ok := m["activityIds"].([]any); ok {
		for _, x := range v {
			ids[fmt.Sprint(x)] = true
		}
	}
	types := map[string]bool{wf.TypeDeposit: true, wf.TypeWithdrawal: true, wf.TypeCredit: true}
	if v, ok := m["activityTypes"].([]any); ok {
		types = map[string]bool{}
		for _, x := range v {
			types[fmt.Sprint(x)] = true
		}
	}
	for _, a := range f.acts {
		if !f.inSpending(a.AccountID) || (len(ids) > 0 && !ids[a.ID]) || !types[a.Type] {
			continue
		}
		items = append(items, f.cashItem(a))
	}
	sort.Slice(items, func(i, j int) bool { return fmt.Sprint(items[i]["id"]) < fmt.Sprint(items[j]["id"]) })
	f.write(w, map[string]any{"items": items, "totalCount": len(items), "net": 0, "baseCurrency": "EUR"})
}
