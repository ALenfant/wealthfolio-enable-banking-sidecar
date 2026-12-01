package wfwrite

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// pick returns one of options, chosen by b.
func pick[T any](b byte, options ...T) T { return options[int(b)%len(options)] }

// fuzzView builds an activity as re-read, from fuzz bytes.
func fuzzView(b []byte) *view {
	at := func(i int) byte {
		if i < len(b) {
			return b[i]
		}
		return 0
	}
	raw := map[string]any{"id": "a1", "accountId": "wf-cash", "currency": "EUR",
		"activityType": pick(at(0), wf.TypeDeposit, wf.TypeWithdrawal, wf.TypeTransferOut),
		"date":         pick(at(1), "2026-11-10T00:00:00+00:00", "2026-11-10T23:30:00Z", "2026-11-11T00:00:00.000+01:00"),
		"amount":       pick(at(2), "10", "10.00", "10.5", "0.1"),
		"status":       pick(at(3), wf.StatusPosted, wf.StatusPending, wf.StatusVoid),
		"comment":      pick[any](at(4), nil, "", "Shop", "mine"),
		"metadata":     map[string]any{"enableBanking": map[string]any{"v": 1}, "flow": map[string]any{"x": 1}},
		"futureField":  "kept", "updatedAt": "u1",
	}
	if at(5)%2 == 1 {
		raw["sourceGroupId"] = "g1"
	}
	js, _ := json.Marshal(raw)
	var act wf.ActivityDetails
	_ = json.Unmarshal(js, &act)
	return &view{id: "a1", raw: normalJSON(raw).(map[string]any), act: &act}
}

func fuzzTarget(b []byte) Target {
	at := func(i int) byte {
		if i < len(b) {
			return b[i]
		}
		return 0
	}
	var t Target
	if at(6)%2 == 1 {
		t.Notes = pick(at(7), str(""), str("Shop"), str("bank B"))
	}
	if at(8)%2 == 1 {
		t.Day = pick(at(9), "2026-11-10", "2026-11-11", "2026-11-12")
	}
	if at(10)%2 == 1 {
		d := decimal.RequireFromString(pick(at(11), "10", "10.000", "11", "0.10"))
		t.Amount = &d
	}
	if at(12)%2 == 1 {
		t.Type = pick(at(13), wf.TypeDeposit, wf.TypeWithdrawal)
	}
	if at(14)%2 == 1 {
		t.Status = pick(at(15), wf.StatusPosted, wf.StatusPending, wf.StatusVoid)
	}
	if at(16)%2 == 1 {
		t.EnableBanking = map[string]any{"v": 1, "recordId": "r"}
	}
	return t
}

func fuzzPerm(b byte, linked bool) fields {
	in := pick(b, BookPending, UpdatePending, MoveDate, VoidFromBank, UserBankFigures, UserMoveDate, UserVoid)
	return permitted(in, b&0x80 != 0, linked, b&0x40 != 0)
}

// The request builder changes only permitted fields, sends the amount only
// when its value changes, always resends the notes, and its requests pass the
// independent check.
func FuzzRequestBuilder(f *testing.F) {
	f.Add([]byte{0, 0, 0, 1, 2, 0, 1, 1, 1, 1, 1, 2, 1, 0, 1, 0, 1, 3})
	f.Add([]byte{1, 2, 1, 2, 3, 1, 1, 2, 1, 2, 1, 1, 0, 1, 1, 2, 0, 0x85})
	f.Fuzz(func(t *testing.T, b []byte) {
		v := fuzzView(b)
		perm := fuzzPerm(byte(len(b))^pickByte(b, 17), v.linked())
		loc, _ := time.LoadLocation("Europe/Paris")
		u := buildUpdate(v, fuzzTarget(b), perm, "op_x", loc)
		u.body["splitReview"] = []wf.SplitEffect{}
		if _, ok := u.body["notes"]; !ok {
			t.Fatal("notes omitted: Wealthfolio would clear them")
		}
		for f := range sentChanges(u.body, v.raw) {
			if !perm[f] {
				t.Fatalf("%s changed without permission %v: %v", f, perm.list(), u.body)
			}
		}
		if a, ok := u.body["amount"]; ok && equalValue("amount", a, v.raw["amount"]) {
			t.Fatalf("amount sent unchanged: %v", a)
		}
		if err := checkUpdate(u.body, v, perm, loc); err != nil {
			t.Fatalf("the builder's request fails the check: %v (%v)", err, u.body)
		}
	})
}

func pickByte(b []byte, i int) byte {
	if i < len(b) {
		return b[i]
	}
	return 0
}

// Whatever is tampered with in a request, the check never accepts one that
// changes something not permitted.
func FuzzCheckUpdate(f *testing.F) {
	f.Add([]byte{0, 0, 0, 1, 2, 0, 1, 1, 1, 1, 1, 2, 1, 0, 1, 0, 1, 3, 0, 1, 2})
	f.Add([]byte{2, 1, 3, 0, 1, 1, 0, 0, 1, 2, 0, 0, 1, 1, 0, 0, 1, 0x90, 5, 3, 7})
	f.Fuzz(func(t *testing.T, b []byte) {
		v := fuzzView(b)
		perm := fuzzPerm(pickByte(b, 17), v.linked())
		loc := time.UTC
		u := buildUpdate(v, fuzzTarget(b), perm, "op_x", loc)
		u.body["splitReview"] = []wf.SplitEffect{}
		keys := []string{"id", "accountId", "currency", "activityType", "activityDate", "notes", "amount", "status", "metadata",
			"quantity", "splitReview"}
		values := []any{nil, "", "x", "2026-11-12", "2026-11-12T00:00:00Z", "10", "10.00", "11", wf.StatusVoid,
			wf.TypeDeposit, `{"enableBanking":{}}`, `{"enableBanking":{},"flow":{}}`, []wf.SplitEffect{{"removedSplits": float64(2)}}}
		k := keys[int(pickByte(b, 18))%len(keys)]
		switch op := pickByte(b, 19) % 3; op {
		case 0:
			delete(u.body, k)
		default:
			u.body[k] = values[int(pickByte(b, 20))%len(values)]
		}
		if checkUpdate(u.body, v, perm, loc) != nil {
			return
		}
		for _, k := range []string{"id", "accountId", "currency"} {
			if !equalValue(rowKey[k], u.body[k], v.raw[rowKey[k]]) {
				t.Fatalf("%s change accepted: %v", k, u.body)
			}
		}
		for f := range sentChanges(u.body, v.raw) {
			if !perm[f] {
				t.Fatalf("%s change accepted without permission %v: %v", f, perm.list(), u.body)
			}
		}
		if _, ok := u.body["notes"]; !ok {
			t.Fatal("a request without notes accepted")
		}
	})
}
