package wffake

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// Edit is what a user changes on an activity in Wealthfolio's form; nil
// fields are left as they are.
type Edit struct {
	Notes, Date, Amount, Type, Status, Subtype *string
	NeedsReview                                *bool
}

// S returns a pointer to s, for Edit fields.
func S(s string) *string { return &s }

// UserEdit applies an edit as Wealthfolio's form saves it: the form sends
// every field back, so the edit goes through the same rules as a PUT.
func (f *Server) UserEdit(id string, e Edit) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	a := f.acts[id]
	if a == nil {
		panic("wffake: no activity " + id)
	}
	body := map[string]any{"accountId": a.AccountID, "activityType": a.Type, "activityDate": a.Date, "currency": a.Currency,
		"notes": deref(a.Notes)}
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
	f.update(a, body)
}

// UserAssign assigns a category to an activity, as a user (source "manual")
// or a rule (source "rule") does. It does not move updatedAt.
func (f *Server) UserAssign(id, taxonomy, category, source string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if !taxonomyFits(f.acts[id].Type, taxonomy) {
		panic(fmt.Sprintf("wffake: Wealthfolio refuses a %s category on a %s", taxonomy, f.acts[id].Type))
	}
	f.assign(f.acts[id], taxonomy, category, source)
}

// UserSplits splits an activity's amount between two categories.
func (f *Server) UserSplits(id string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	a := f.acts[id]
	tax := "spending_categories"
	if taxonomyFits(a.Type, "income_sources") {
		tax = "income_sources"
	}
	f.setSplits(a, []map[string]any{{"taxonomyId": tax, "categoryId": "c1", "amount": "1"},
		{"taxonomyId": tax, "categoryId": "c2", "amount": "1"}})
}

// UserEvent tags an activity with an event.
func (f *Server) UserEvent(id, event string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.events[id] = event
}

// UserDelete deletes an activity (and its linked group) as the user does.
func (f *Server) UserDelete(id string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if a := f.acts[id]; a != nil {
		f.deleteGroup(a)
	}
}

// UserLink links a withdrawal and a deposit into a transfer, as Wealthfolio's
// "link transfer" does.
func (f *Server) UserLink(outID, inID string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.n++
	group := fmt.Sprintf("grp%d", f.n)
	for id, typ := range map[string]string{outID: wf.TypeTransferOut, inID: wf.TypeTransferIn} {
		a := f.acts[id]
		g := group
		a.Type, a.SourceGroupID = typ, &g
		a.UpdatedAt, a.IsUserModified = f.tick(), true
	}
}

// SetSpending turns Spending on or off for the given accounts.
func (f *Server) SetSpending(enabled bool, accounts ...string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.spending.Enabled, f.spending.AccountIDs = enabled, append([]string{}, accounts...)
}

// ExtraField sets a field a newer Wealthfolio might add to an activity.
func (f *Server) ExtraField(id, key string, value any) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	a := f.acts[id]
	if a.Extra == nil {
		a.Extra = map[string]any{}
	}
	a.Extra[key] = value
}

// HideAccount archives or restores a Wealthfolio account.
func (f *Server) HideAccount(id string, hidden bool) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.archived[id] = hidden
}

// Get returns an activity as the sidecar's client decodes it.
func (f *Server) Get(id string) wf.ActivityDetails {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	var d wf.ActivityDetails
	if a := f.acts[id]; a != nil {
		b, _ := json.Marshal(f.row(a))
		_ = json.Unmarshal(b, &d)
	}
	return d
}

// Raw returns an activity's row as /activities/search returns it (nil if gone).
func (f *Server) Raw(id string) map[string]any {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if a := f.acts[id]; a != nil {
		return f.row(a)
	}
	return nil
}

// All returns every activity, ordered by id.
func (f *Server) All() []wf.ActivityDetails {
	f.Mu.Lock()
	ids := make([]string, 0, len(f.acts))
	for id := range f.acts {
		ids = append(ids, id)
	}
	f.Mu.Unlock()
	sort.Strings(ids)
	out := make([]wf.ActivityDetails, 0, len(ids))
	for _, id := range ids {
		out = append(out, f.Get(id))
	}
	return out
}

// Assignments returns an activity's category assignments.
func (f *Server) Assignments(id string) []Assignment {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return append([]Assignment(nil), f.assignments[id]...)
}

// SplitCount returns how many splits an activity has.
func (f *Server) SplitCount(id string) int {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return len(f.splits[id])
}

// Event returns an activity's event tag ("" if none).
func (f *Server) Event(id string) string {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return f.events[id]
}

// DeleteByComment deletes the activities whose notes contain substr.
func (f *Server) DeleteByComment(substr string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for _, a := range f.acts {
		if a.Notes != nil && strings.Contains(*a.Notes, substr) {
			f.deleteGroup(a)
		}
	}
}

// Rekey changes an activity's source record id and idempotency key, and the
// record ids in its sidecar metadata, as an older sidecar would have written
// them.
func (f *Server) Rekey(id, sourceRecordID, key string, recordIDs []string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	a := f.acts[id]
	if a.IdempotencyKey != nil {
		delete(f.keys, *a.IdempotencyKey)
	}
	a.SourceRecordID, a.IdempotencyKey = &sourceRecordID, &key
	f.keys[key] = id
	if meta, ok := a.Metadata["enableBanking"].(map[string]any); ok && len(recordIDs) > 0 {
		ids := make([]any, len(recordIDs))
		for i, r := range recordIDs {
			ids[i] = r
		}
		meta["recordId"], meta["recordIds"] = recordIDs[0], ids
	}
}

// Len returns how many activities exist.
func (f *Server) Len() int {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return len(f.acts)
}
