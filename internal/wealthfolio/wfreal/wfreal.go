//go:build contract

// Package wfreal acts on a real Wealthfolio as its user does, for tests that
// run the same scenarios on the simulated server (wffake) and a real one.
package wfreal

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/shopspring/decimal"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfcontract"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
)

// SharedLogin returns an HTTP client for the sidecar's connections that logs
// in to Wealthfolio once: the first login goes through, and later ones get
// its response again. Wealthfolio allows five logins a minute, and every
// test harness opens a new connection.
func SharedLogin() *http.Client {
	return &http.Client{Transport: &loginOnce{}}
}

type loginOnce struct {
	mu     sync.Mutex
	status int
	header http.Header
	body   []byte
}

func (l *loginOnce) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(req.URL.Path, "/auth/login") {
		return http.DefaultTransport.RoundTrip(req)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.header == nil {
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode/100 != 2 {
			resp.Body = io.NopCloser(bytes.NewReader(body))
			return resp, nil
		}
		l.status, l.header, l.body = resp.StatusCode, resp.Header.Clone(), body
	}
	return &http.Response{StatusCode: l.status, Status: http.StatusText(l.status), Header: l.header.Clone(),
		Body: io.NopCloser(bytes.NewReader(l.body)), Request: req, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1}, nil
}

// eventType is one of the event types a new Wealthfolio database holds.
const eventType = "255600dc-c2a3-47e0-979d-a602c21fc337"

// Real acts on a real Wealthfolio as its user does in the app's screens,
// with the same methods as wffake.Server, so a test runs unchanged on both.
// It fails the test it was made for on any error.
type Real struct {
	t        testing.TB
	c        *wfcontract.Client
	accounts []string
	events   map[string]string // event name → id
}

// NewReal returns a Real acting through c for the test t.
func NewReal(t testing.TB, c *wfcontract.Client) *Real {
	return &Real{t: t, c: c, events: map[string]string{}}
}

func (r *Real) must(method, path string, body, out any) {
	r.t.Helper()
	if err := r.c.Do(method, path, body, out); err != nil {
		r.t.Fatalf("%s %s: %v", method, path, err)
	}
}

// Account creates a cash account in EUR and returns its id.
func (r *Real) Account(name string) string {
	r.t.Helper()
	var a Raw
	r.must(http.MethodPost, "/accounts", Raw{"name": name, "accountType": "CASH", "currency": "EUR", "isDefault": false,
		"isActive": true, "trackingMode": "TRANSACTIONS"}, &a)
	id := a["id"].(string)
	r.accounts = append(r.accounts, id)
	return id
}

func (r *Real) search(req Raw) []Raw {
	r.t.Helper()
	var resp struct {
		Data []Raw `json:"data"`
	}
	req["page"], req["sort"] = 0, Raw{"id": "date", "desc": false}
	r.must(http.MethodPost, "/activities/search", req, &resp)
	return resp.Data
}

// Raw returns an activity as the search returns it, or nil if it is gone.
func (r *Real) Raw(id string) map[string]any {
	r.t.Helper()
	for _, a := range r.search(Raw{"pageSize": 2, "activityIdFilter": []string{id}}) {
		if a["id"] == id {
			return a
		}
	}
	return nil
}

func details(raw map[string]any) wf.ActivityDetails {
	var d wf.ActivityDetails
	if raw != nil {
		b, _ := json.Marshal(raw)
		_ = json.Unmarshal(b, &d)
	}
	return d
}

// Get returns an activity as the sidecar's client decodes it (zero if gone).
func (r *Real) Get(id string) wf.ActivityDetails { return details(r.Raw(id)) }

// Has reports whether an activity exists.
func (r *Real) Has(id string) bool { return r.Raw(id) != nil }

// All returns the activities of the accounts this Real created.
func (r *Real) All() []wf.ActivityDetails {
	r.t.Helper()
	var out []wf.ActivityDetails
	for _, a := range r.search(Raw{"pageSize": 1000, "accountIdFilter": r.accounts}) {
		out = append(out, details(a))
	}
	return out
}

// UserEdit edits an activity as Wealthfolio's form saves it: every field is
// sent back, with the edit applied.
func (r *Real) UserEdit(id string, e wffake.Edit) {
	r.t.Helper()
	a := r.Raw(id)
	body := Raw{"id": id, "accountId": a["accountId"], "activityType": a["activityType"], "activityDate": a["date"],
		"currency": a["currency"], "notes": a["comment"], "amount": a["amount"], "status": a["status"],
		"needsReview": a["needsReview"], "subtype": a["subtype"]}
	set := func(k string, v *string) {
		if v != nil {
			body[k] = *v
		}
	}
	set("notes", e.Notes)
	set("activityDate", e.Date)
	set("amount", e.Amount)
	set("activityType", e.Type)
	set("status", e.Status)
	set("subtype", e.Subtype)
	if e.NeedsReview != nil {
		body["needsReview"] = *e.NeedsReview
	}
	r.must(http.MethodPut, "/activities", body, nil)
}

// UserAssign sets a category: by hand (source manual), or through a rule
// matching the activity's notes, run once and then deleted (source rule).
// Wealthfolio's API cannot set the import source.
func (r *Real) UserAssign(id, taxonomy, category, source string) {
	r.t.Helper()
	switch source {
	case wf.SourceManual:
		r.must(http.MethodPut, "/spending/activities/"+id+"/assignments", Raw{"taxonomyId": taxonomy, "categoryId": category}, nil)
	case wf.SourceRule:
		notes, _ := r.Raw(id)["comment"].(string)
		rule := newUUID()
		r.must(http.MethodPost, "/spending/rules/upsert", Raw{"id": rule, "name": "test rule", "pattern": notes,
			"matchType": "contains", "taxonomyId": taxonomy, "categoryId": category}, nil)
		r.must(http.MethodPost, "/spending/rules/rerun", Raw{"onlyUncategorized": true}, nil)
		r.must(http.MethodDelete, "/spending/rules/"+rule, nil, nil)
	default:
		r.t.Fatalf("a category with source %q cannot be set through the API", source)
	}
}

// UserSplits splits an activity's amount in two halves between two
// categories of the taxonomy that fits its type.
func (r *Real) UserSplits(id string) {
	r.t.Helper()
	a := r.Raw(id)
	amt, err := decimal.NewFromString(fmt.Sprint(a["amount"]))
	if err != nil {
		r.t.Fatalf("amount of %s: %v", id, err)
	}
	half := amt.Abs().Div(decimal.NewFromInt(2)).Round(2)
	rest := amt.Abs().Sub(half)
	tax, c1, c2 := "spending_categories", "cat_groceries", "cat_shopping"
	if t := a["activityType"]; t == wf.TypeDeposit || t == wf.TypeCredit || t == wf.TypeTransferIn {
		tax, c1, c2 = "income_sources", "cat_income_employment", "cat_income_other"
	}
	r.must(http.MethodPut, "/spending/activities/"+id+"/splits", []Raw{
		{"taxonomyId": tax, "categoryId": c1, "amount": half.String()},
		{"taxonomyId": tax, "categoryId": c2, "amount": rest.String()}}, nil)
}

// UserEvent tags an activity with the event of that name, created on first
// use.
func (r *Real) UserEvent(id, name string) {
	r.t.Helper()
	ev, ok := r.events[name]
	if !ok {
		var e Raw
		r.must(http.MethodPost, "/spending/events", Raw{"name": name, "eventTypeId": eventType,
			"startDate": "2026-01-01", "endDate": "2026-12-31"}, &e)
		ev = e["id"].(string)
		r.events[name] = ev
	}
	r.must(http.MethodPut, "/spending/cash-activities/"+id+"/event", Raw{"eventId": ev}, nil)
}

// UserLink converts a withdrawal and a deposit to a transfer, as the user's
// "convert to transfer" does.
func (r *Real) UserLink(outID, inID string) {
	r.t.Helper()
	r.must(http.MethodPost, "/activities/convert-to-transfer", Raw{"activityId": outID, "counterpartActivityId": inID}, nil)
}

// SetSpending turns Spending on for exactly these accounts, or off.
func (r *Real) SetSpending(enabled bool, accounts ...string) {
	r.t.Helper()
	if accounts == nil {
		accounts = []string{}
	}
	r.must(http.MethodPut, "/spending/settings", Raw{"enabled": enabled, "accountIds": accounts}, nil)
}

// Assignments returns an activity's categories. Outside Spending they cannot
// be read, and none is returned.
func (r *Real) Assignments(id string) []wffake.Assignment {
	r.t.Helper()
	var as []Raw
	if err := r.c.Do(http.MethodGet, "/spending/activities/"+id+"/assignments", nil, &as); err != nil {
		return nil
	}
	var out []wffake.Assignment
	for _, a := range as {
		out = append(out, wffake.Assignment{ID: fmt.Sprint(a["id"]), TaxonomyID: fmt.Sprint(a["taxonomyId"]),
			CategoryID: fmt.Sprint(a["categoryId"]), Source: fmt.Sprint(a["source"])})
	}
	return out
}

// SplitCount returns how many splits an activity has; outside Spending they
// cannot be read and 0 is returned.
func (r *Real) SplitCount(id string) int {
	r.t.Helper()
	var ss []Raw
	if err := r.c.Do(http.MethodGet, "/spending/activities/"+id+"/splits", nil, &ss); err != nil {
		return 0
	}
	return len(ss)
}

// Event returns the name of the event an activity is tagged with, "" if
// none or if Spending does not list it.
func (r *Real) Event(id string) string {
	r.t.Helper()
	var res struct {
		Items []Raw `json:"items"`
	}
	r.must(http.MethodPost, "/spending/cash-activities/search", Raw{"activityIds": []string{id},
		"activityTypes": []string{wf.TypeDeposit, wf.TypeWithdrawal, wf.TypeCredit, wf.TypeTransferIn, wf.TypeTransferOut},
		"limit":         10}, &res)
	for _, it := range res.Items {
		for name, ev := range r.events {
			if it["id"] == id && it["eventId"] == ev {
				return name
			}
		}
	}
	return ""
}

// Raw is a JSON object.
type Raw = map[string]any

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
