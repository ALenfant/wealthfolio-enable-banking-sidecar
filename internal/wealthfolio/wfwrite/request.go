package wfwrite

import (
	"encoding/json"
	"maps"
	"reflect"
	"time"

	"github.com/shopspring/decimal"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// Target is what a write should make of an activity. Empty fields stay as
// they are.
type Target struct {
	Notes  *string
	Day    string // YYYY-MM-DD in Location
	Amount *decimal.Decimal
	Type   string
	Status string
	// EnableBanking is the sidecar's own metadata object; nil keeps the
	// stored one.
	EnableBanking map[string]any
	// Location is the time zone of Day (nil: the writer's).
	Location *time.Location
}

// required are the fields Wealthfolio needs in every update.
var required = []string{"id", "accountId", "activityType", "activityDate", "currency"}

// clearedWhenOmitted are the update fields Wealthfolio clears when an update
// omits them; the contract omission probe keeps this list true. They are
// always sent, as re-read unless the write changes them. Every other field
// is omitted unless the write changes it, so Wealthfolio keeps it, fields the
// sidecar does not know included.
var clearedWhenOmitted = []string{"notes"}

// rowKey is the search-row key of each update field.
var rowKey = map[string]string{"id": "id", "accountId": "accountId", "activityType": "activityType",
	"activityDate": "date", "currency": "currency", "notes": "comment", "amount": "amount", "status": "status"}

// update is a minimal update request.
type update struct {
	body    map[string]any
	changes fields // what the body changes
	dropped fields // what the target asks for but may not change
	meta    bool   // the body changes the sidecar's metadata beyond the operation id
}

// buildUpdate returns the update that moves the activity towards the target,
// within perm. op is written into the sidecar's metadata.
func buildUpdate(v *view, t Target, perm fields, op string, loc *time.Location) update {
	u := update{body: map[string]any{}, changes: fields{}, dropped: fields{}}
	for _, k := range required {
		u.body[k] = v.raw[rowKey[k]]
	}
	for _, k := range clearedWhenOmitted {
		u.body[k] = v.raw[rowKey[k]]
	}
	want := func(f Field, differs bool) bool {
		if !differs {
			return false
		}
		if !perm[f] {
			u.dropped[f] = true
			return false
		}
		u.changes[f] = true
		return true
	}
	if t.Notes != nil && want(Notes, !samePtr(v.act.Comment, t.Notes)) {
		u.body["notes"] = *t.Notes
	}
	if t.Day != "" && want(Date, wf.LocalDay(v.act.Date, loc) != t.Day) {
		u.body["activityDate"] = t.Day
	}
	if t.Amount != nil && want(Amount, !sameDecimal(v.act.Amount, *t.Amount)) {
		u.body["amount"] = t.Amount.String()
	}
	if t.Type != "" && want(Type, t.Type != v.act.ActivityType) {
		u.body["activityType"] = t.Type
	}
	if t.Status != "" && want(Status, t.Status != v.act.Status) {
		u.body["status"] = t.Status
	}
	eb := storedEB(v.raw)
	if t.EnableBanking != nil {
		u.meta = !reflect.DeepEqual(normalJSON(withoutOp(eb)), normalJSON(withoutOp(t.EnableBanking)))
		eb = maps.Clone(t.EnableBanking)
	}
	if eb == nil {
		eb = map[string]any{}
	}
	eb["op"] = op
	b, _ := json.Marshal(map[string]any{"enableBanking": eb})
	u.body["metadata"] = string(b)
	return u
}

// empty reports whether the update would change nothing but the operation id.
func (u update) empty() bool { return len(u.changes) == 0 && !u.meta }

func storedEB(raw map[string]any) map[string]any {
	md, _ := raw["metadata"].(map[string]any)
	eb, _ := md["enableBanking"].(map[string]any)
	return maps.Clone(eb)
}

func withoutOp(m map[string]any) map[string]any {
	m = maps.Clone(m)
	delete(m, "op")
	return m
}

// opOf returns the operation id stored in an activity's metadata.
func opOf(raw map[string]any) string {
	s, _ := storedEB(raw)["op"].(string)
	return s
}

// normalJSON round-trips v through JSON, so values compare as Wealthfolio
// returns them.
func normalJSON(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func samePtr(a, b *string) bool {
	if a == nil || b == nil {
		return (a == nil || *a == "") && (b == nil || *b == "")
	}
	return *a == *b
}

func sameDecimal(a *string, b decimal.Decimal) bool {
	if a == nil {
		return false
	}
	d, err := decimal.NewFromString(*a)
	return err == nil && d.Equal(b)
}
