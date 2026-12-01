package wfcontract

import (
	"errors"
	"net/http"
	"testing"

	"github.com/shopspring/decimal"
)

// Raw is a JSON object as Wealthfolio returns it.
type Raw = map[string]any

// session wraps a client for one scenario, failing its test on errors.
type session struct {
	t *testing.T
	c *Client
}

func (s session) call(method, path string, body, out any) error {
	return s.c.Do(method, path, body, out)
}

func (s session) must(method, path string, body, out any) {
	s.t.Helper()
	if err := s.c.Do(method, path, body, out); err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
}

// account creates a cash account (the sidecar itself never does).
func (s session) account(name string) string {
	s.t.Helper()
	var a Raw
	s.must(http.MethodPost, "/accounts", Raw{"name": name, "accountType": "CASH", "currency": "EUR", "isDefault": false,
		"isActive": true, "trackingMode": "TRANSACTIONS"}, &a)
	return a["id"].(string)
}

// read returns an activity as the search endpoint returns it.
func (s session) read(id string) Raw {
	s.t.Helper()
	var resp struct {
		Data []Raw `json:"data"`
	}
	s.must(http.MethodPost, "/activities/search", Raw{"page": 0, "pageSize": 2, "activityIdFilter": []string{id},
		"sort": Raw{"id": "date", "desc": false}}, &resp)
	for _, r := range resp.Data {
		if r["id"] == id {
			return r
		}
	}
	s.t.Fatalf("activity %s not found", id)
	return nil
}

// put sends a minimal update: the required fields as re-read plus extra.
func (s session) put(cur Raw, extra Raw) (Raw, error) {
	body := Raw{"id": cur["id"], "accountId": cur["accountId"], "activityType": cur["activityType"],
		"activityDate": cur["date"], "currency": cur["currency"]}
	for k, v := range extra {
		body[k] = v
	}
	var out Raw
	err := s.call(http.MethodPut, "/activities", body, &out)
	return out, err
}

func (s session) create(typ, account, date, amount, notes, key string) Raw {
	s.t.Helper()
	var out Raw
	s.must(http.MethodPost, "/activities", Raw{"accountId": account, "activityType": typ, "activityDate": date,
		"amount": amount, "currency": "EUR", "status": "POSTED", "notes": notes, "sourceSystem": "ENABLE_BANKING",
		"sourceRecordId": key, "idempotencyKey": key, "metadata": `{"enableBanking":{"v":1}}`}, &out)
	return out
}

func (s session) assign(id, taxonomy, category string) {
	s.t.Helper()
	s.must(http.MethodPut, "/spending/activities/"+id+"/assignments", Raw{"taxonomyId": taxonomy, "categoryId": category}, nil)
}

func (s session) splits(id string) []Raw {
	s.t.Helper()
	var out []Raw
	s.must(http.MethodGet, "/spending/activities/"+id+"/splits", nil, &out)
	return out
}

func refused(err error) bool {
	var h *HTTPError
	return errors.As(err, &h) && h.Status >= 400 && h.Status < 500
}

func decimalEq(a any, b string) bool {
	s, ok := a.(string)
	if !ok {
		return false
	}
	x, err1 := decimal.NewFromString(s)
	y, err2 := decimal.NewFromString(b)
	return err1 == nil && err2 == nil && x.Equal(y)
}

// Facts runs every scenario pinning a Wealthfolio behaviour the write guard
// relies on, against the server c is connected to.
func Facts(t *testing.T, c *Client) {
	s := session{t, c}
	cash, other := s.account("Facts"), s.account("Facts 2")
	outside, outside2 := s.account("Facts outside"), s.account("Facts outside 2")
	s.must(http.MethodPut, "/spending/settings", Raw{"enabled": true, "accountIds": []string{cash, other}}, nil)
	const deposit, withdrawal = "DEPOSIT", "WITHDRAWAL"

	t.Run("create: response updatedAt is the stored one; not user-modified", func(t *testing.T) {
		s := session{t, c}
		a := s.create(deposit, cash, "2026-05-01", "25", "first", "F-CREATE")
		r := s.read(a["id"].(string))
		if a["updatedAt"] != r["updatedAt"] || r["isUserModified"] != false {
			t.Fatalf("create %v, read %v / %v", a["updatedAt"], r["updatedAt"], r["isUserModified"])
		}
	})

	t.Run("PUT: reassigns updatedAt and sets isUserModified, even unchanged", func(t *testing.T) {
		s := session{t, c}
		a := s.read(s.create(deposit, cash, "2026-05-02", "25", "same", "F-PUT")["id"].(string))
		out, err := s.put(a, Raw{"notes": "same"})
		if err != nil {
			t.Fatal(err)
		}
		r := s.read(a["id"].(string))
		if r["updatedAt"] == a["updatedAt"] || r["isUserModified"] != true || out["updatedAt"] != r["updatedAt"] {
			t.Fatalf("before %v, after %v (response %v), modified %v", a["updatedAt"], r["updatedAt"], out["updatedAt"], r["isUserModified"])
		}
	})

	t.Run("PUT omission probe: notes cleared, others kept, unknown keys ignored, date byte for byte", func(t *testing.T) {
		s := session{t, c}
		var a Raw
		s.must(http.MethodPost, "/activities", Raw{"accountId": cash, "activityType": deposit, "activityDate": "2026-05-03",
			"amount": "25", "currency": "EUR", "status": "PENDING", "notes": "kept?", "needsReview": true,
			"metadata": `{"enableBanking":{"v":1},"other":{"x":1}}`, "idempotencyKey": "F-OMIT"}, &a)
		cur := s.read(a["id"].(string))
		if _, err := s.put(cur, Raw{"someFutureField": 42}); err != nil {
			t.Fatalf("unknown key refused: %v", err)
		}
		r := s.read(a["id"].(string))
		if r["comment"] != nil && r["comment"] != "" {
			t.Errorf("omitted notes kept: %v", r["comment"])
		}
		if !decimalEq(r["amount"], "25") || r["status"] != "PENDING" || r["needsReview"] != true || r["date"] != cur["date"] {
			t.Errorf("omitted fields changed: amount %v status %v needsReview %v date %v→%v", r["amount"], r["status"], r["needsReview"], cur["date"], r["date"])
		}
		meta, _ := r["metadata"].(Raw)
		if meta == nil || meta["other"] == nil || meta["enableBanking"] == nil {
			t.Errorf("omitted metadata not kept: %v", r["metadata"])
		}
		if _, err := s.put(r, Raw{"notes": "n", "metadata": `{"enableBanking":{"v":2}}`}); err != nil {
			t.Fatal(err)
		}
		meta, _ = s.read(a["id"].(string))["metadata"].(Raw)
		eb, _ := meta["enableBanking"].(Raw)
		if meta["other"] == nil || eb == nil || eb["v"] != float64(2) {
			t.Errorf("metadata merge: %v", meta)
		}
	})

	withSplits := func(s session, key string) Raw {
		a := s.read(s.create(deposit, cash, "2026-05-04", "25", "split me", key)["id"].(string))
		s.must(http.MethodPut, "/spending/activities/"+a["id"].(string)+"/splits", []Raw{
			{"taxonomyId": "income_sources", "categoryId": "cat_income_employment", "amount": "15"},
			{"taxonomyId": "income_sources", "categoryId": "cat_income_other", "amount": "10"}}, nil)
		if len(s.splits(a["id"].(string))) != 2 {
			s.t.Fatal("splits not stored")
		}
		return s.read(a["id"].(string))
	}

	t.Run("splits: kept by notes, date and status; deleted by an amount change", func(t *testing.T) {
		s := session{t, c}
		a := withSplits(s, "F-SPLIT-1")
		id := a["id"].(string)
		if _, err := s.put(a, Raw{"notes": "new notes", "status": "PENDING"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.put(s.read(id), Raw{"notes": "new notes", "activityDate": "2026-05-05"}); err != nil {
			t.Fatal(err)
		}
		if n := len(s.splits(id)); n != 2 {
			t.Fatalf("splits after notes/status/date: %d", n)
		}
		if _, err := s.put(s.read(id), Raw{"notes": "new notes", "amount": "26"}); err != nil {
			t.Fatal(err)
		}
		if n := len(s.splits(id)); n != 0 {
			t.Fatalf("splits after an amount change: %d", n)
		}
	})

	t.Run("splits: the same amount written differently deletes them", func(t *testing.T) {
		s := session{t, c}
		a := withSplits(s, "F-SPLIT-2")
		if _, err := s.put(a, Raw{"notes": "split me", "amount": "25.00"}); err != nil {
			t.Fatal(err)
		}
		if n := len(s.splits(a["id"].(string))); n != 0 {
			t.Fatalf("splits after resending 25 as 25.00: %d", n)
		}
	})

	t.Run("categories: by hand is manual, by rule is rule; neither moves updatedAt", func(t *testing.T) {
		s := session{t, c}
		a := s.read(s.create(withdrawal, cash, "2026-05-06", "9", "RULEPAYEE thing", "F-CAT")["id"].(string))
		b := s.read(s.create(deposit, cash, "2026-05-06", "8", "hand", "F-CAT-2")["id"].(string))
		s.assign(b["id"].(string), "income_sources", "cat_income_other")
		s.must(http.MethodPost, "/spending/rules/upsert", Raw{"id": "3f1d2b9e-7c4a-4e8b-9a61-5d2c8e7f0a13", "name": "r",
			"pattern": "RULEPAYEE", "matchType": "contains", "taxonomyId": "spending_categories", "categoryId": "cat_food"}, nil)
		s.must(http.MethodPost, "/spending/rules/rerun", Raw{"onlyUncategorized": true}, nil)
		source := func(id string) any {
			var as []Raw
			s.must(http.MethodGet, "/spending/activities/"+id+"/assignments", nil, &as)
			if len(as) != 1 {
				return len(as)
			}
			return as[0]["source"]
		}
		if v := source(b["id"].(string)); v != "manual" {
			t.Errorf("by hand: %v", v)
		}
		if v := source(a["id"].(string)); v != "rule" {
			t.Errorf("by rule: %v", v)
		}
		if s.read(b["id"].(string))["updatedAt"] != b["updatedAt"] {
			t.Error("assigning a category moved updatedAt")
		}
	})

	t.Run("event tag: readable only through cash search; does not move updatedAt", func(t *testing.T) {
		s := session{t, c}
		a := s.read(s.create(deposit, cash, "2026-05-07", "7", "trip", "F-EVENT")["id"].(string))
		var ev Raw
		s.must(http.MethodPost, "/spending/events", Raw{"name": "Trip", "eventTypeId": "255600dc-c2a3-47e0-979d-a602c21fc337",
			"startDate": "2026-05-01", "endDate": "2026-05-31"}, &ev)
		s.must(http.MethodPut, "/spending/cash-activities/"+a["id"].(string)+"/event", Raw{"eventId": ev["id"]}, nil)
		var res struct {
			Items []Raw `json:"items"`
		}
		s.must(http.MethodPost, "/spending/cash-activities/search", Raw{"activityIds": []string{a["id"].(string)},
			"activityTypes": []string{deposit, withdrawal, "TRANSFER_IN", "TRANSFER_OUT"}, "limit": 10}, &res)
		if len(res.Items) != 1 || res.Items[0]["eventId"] != ev["id"] {
			t.Fatalf("cash search: %v", res.Items)
		}
		for _, k := range []string{"assignments", "splits"} {
			if _, ok := res.Items[0][k]; !ok {
				t.Errorf("cash search item lacks %s: %v", k, res.Items[0])
			}
		}
		if s.read(a["id"].(string))["updatedAt"] != a["updatedAt"] {
			t.Error("tagging an event moved updatedAt")
		}
	})

	t.Run("spending reads outside Spending: empty search, per-activity errors", func(t *testing.T) {
		s := session{t, c}
		a := s.create(deposit, outside, "2026-05-08", "6", "outside", "F-OUT")
		var res struct {
			Items []Raw `json:"items"`
		}
		s.must(http.MethodPost, "/spending/cash-activities/search", Raw{"activityIds": []string{a["id"].(string)}, "limit": 10}, &res)
		if len(res.Items) != 0 {
			t.Errorf("an account outside Spending is listed: %v", res.Items)
		}
		var as []Raw
		if err := s.call(http.MethodGet, "/spending/activities/"+a["id"].(string)+"/assignments", nil, &as); !refused(err) {
			t.Errorf("assignments of an account outside Spending: %v, %v", as, err)
		}
	})

	t.Run("spending writes outside Spending: categories, splits and event tags refused", func(t *testing.T) {
		s := session{t, c}
		id := s.create(withdrawal, outside, "2026-05-08", "6", "outside", "F-OUT-W")["id"].(string)
		if err := s.call(http.MethodPut, "/spending/activities/"+id+"/assignments",
			Raw{"taxonomyId": "spending_categories", "categoryId": "cat_shopping"}, nil); !refused(err) {
			t.Errorf("a category outside Spending: %v", err)
		}
		if err := s.call(http.MethodPut, "/spending/activities/"+id+"/splits", []Raw{
			{"taxonomyId": "spending_categories", "categoryId": "cat_shopping", "amount": "3"},
			{"taxonomyId": "spending_categories", "categoryId": "cat_groceries", "amount": "3"}}, nil); !refused(err) {
			t.Errorf("splits outside Spending: %v", err)
		}
		var ev Raw
		s.must(http.MethodPost, "/spending/events", Raw{"name": "Outside", "eventTypeId": "255600dc-c2a3-47e0-979d-a602c21fc337",
			"startDate": "2026-05-01", "endDate": "2026-05-31"}, &ev)
		if err := s.call(http.MethodPut, "/spending/cash-activities/"+id+"/event", Raw{"eventId": ev["id"]}, nil); !refused(err) {
			t.Errorf("an event tag outside Spending: %v", err)
		}
	})

	t.Run("conversion outside Spending: the review and the conversion are accepted", func(t *testing.T) {
		s := session{t, c}
		w := s.create(withdrawal, outside, "2026-05-09", "45", "out", "F-OUT-CV-W")
		d := s.create(deposit, outside2, "2026-05-09", "45", "in", "F-OUT-CV-D")
		req := Raw{"activityId": w["id"], "counterpartActivityId": d["id"]}
		var effects []Raw
		s.must(http.MethodPost, "/activities/convert-to-transfer/split-effects", req, &effects)
		req["splitReview"] = effects
		s.must(http.MethodPost, "/activities/convert-to-transfer", req, nil)
		if r := s.read(w["id"].(string)); r["activityType"] != "TRANSFER_OUT" || r["sourceGroupId"] == nil {
			t.Fatalf("not converted: %v %v", r["activityType"], r["sourceGroupId"])
		}
	})

	t.Run("review: a stale review refuses the PUT; a missing one is accepted", func(t *testing.T) {
		s := session{t, c}
		a := s.read(s.create(deposit, cash, "2026-05-09", "5", "review", "F-REVIEW")["id"].(string))
		id := a["id"].(string)
		upd := Raw{"id": id, "accountId": a["accountId"], "activityType": a["activityType"], "activityDate": a["date"],
			"currency": a["currency"], "notes": "review", "status": "PENDING"}
		var effects [][]Raw
		s.must(http.MethodPost, "/activities/split-effects", []Raw{upd}, &effects)
		if len(effects) != 1 || len(effects[0]) != 1 || effects[0][0]["fingerprint"] == "" {
			t.Fatalf("split effects: %v", effects)
		}
		if _, err := s.put(a, Raw{"notes": "user edit"}); err != nil {
			t.Fatal(err)
		}
		upd["splitReview"] = effects[0]
		if err := s.call(http.MethodPut, "/activities", upd, nil); !refused(err) {
			t.Fatalf("stale review accepted: %v", err)
		}
		if s.read(id)["comment"] != "user edit" {
			t.Fatal("the refused write changed the row")
		}
		cur := s.read(id)
		upd["activityDate"], upd["notes"] = cur["date"], "user edit"
		delete(upd, "splitReview")
		s.must(http.MethodPost, "/activities/split-effects", []Raw{upd}, &effects)
		upd["splitReview"] = effects[0]
		s.must(http.MethodPut, "/activities", upd, nil)
		cur = s.read(id)
		upd["activityDate"] = cur["date"]
		delete(upd, "splitReview")
		s.must(http.MethodPost, "/activities/split-effects", []Raw{upd}, &effects)
		s.assign(id, "income_sources", "cat_income_other")
		upd["splitReview"] = effects[0]
		if err := s.call(http.MethodPut, "/activities", upd, nil); !refused(err) {
			t.Fatalf("a review taken before a category was assigned: %v", err)
		}
	})

	// pair creates a withdrawal and a deposit and converts them into a linked transfer.
	pair := func(s session, date, amount, key string) (string, string) {
		w := s.create(withdrawal, cash, date, amount, key+" out", key+"-OUT")
		d := s.create(deposit, other, date, amount, key+" in", key+"-IN")
		s.must(http.MethodPost, "/activities/convert-to-transfer", Raw{"activityId": w["id"], "counterpartActivityId": d["id"]}, nil)
		return w["id"].(string), d["id"].(string)
	}

	t.Run("linked pair: updating one side also writes the other; the response holds one side", func(t *testing.T) {
		s := session{t, c}
		w, d := pair(s, "2026-05-10", "30", "F-PAIR")
		out, in := s.read(w), s.read(d)
		resp, err := s.put(out, Raw{"notes": out["comment"], "activityDate": "2026-05-12T00:00:00+00:00"})
		if err != nil {
			t.Fatal(err)
		}
		in2 := s.read(d)
		if in2["updatedAt"] == in["updatedAt"] || in2["isUserModified"] != true {
			t.Errorf("the other side was not written: updatedAt %v → %v, modified %v", in["updatedAt"], in2["updatedAt"], in2["isUserModified"])
		}
		if in2["comment"] != in["comment"] {
			t.Errorf("the other side's notes changed: %v → %v", in["comment"], in2["comment"])
		}
		if resp["id"] != w {
			t.Errorf("response is not the updated side: %v", resp["id"])
		}
	})

	t.Run("review: binds the request it was taken for", func(t *testing.T) {
		s := session{t, c}
		a := withSplits(s, "F-BIND")
		upd := Raw{"id": a["id"], "accountId": a["accountId"], "activityType": a["activityType"], "activityDate": a["date"],
			"currency": a["currency"], "notes": a["comment"]}
		var effects [][]Raw
		s.must(http.MethodPost, "/activities/split-effects", []Raw{upd}, &effects)
		upd["amount"], upd["splitReview"] = "26", effects[0]
		if err := s.call(http.MethodPut, "/activities", upd, nil); !refused(err) {
			t.Fatalf("a review of a notes-only edit let an amount change through: %v", err)
		}
		if n := len(s.splits(a["id"].(string))); n != 2 {
			t.Fatalf("the refused write removed splits: %d left", n)
		}
	})

	t.Run("linked pair: the review covers both sides; status and amount travel, date and notes stay", func(t *testing.T) {
		s := session{t, c}
		w, d := pair(s, "2026-05-17", "80", "F-PAIRREV")
		out, in := s.read(w), s.read(d)
		upd := Raw{"id": w, "accountId": out["accountId"], "activityType": out["activityType"], "activityDate": "2026-05-18T00:00:00+00:00",
			"currency": out["currency"], "notes": "moved", "amount": "81"}
		var effects [][]Raw
		s.must(http.MethodPost, "/activities/split-effects", []Raw{upd}, &effects)
		if len(effects) != 1 || len(effects[0]) != 2 || effects[0][0]["activityId"] != w || effects[0][1]["activityId"] != d {
			t.Fatalf("linked review: %v", effects)
		}
		upd["splitReview"] = effects[0][:1]
		if err := s.call(http.MethodPut, "/activities", upd, nil); !refused(err) {
			t.Fatalf("a review of one side only: %v", err)
		}
		upd["splitReview"] = effects[0]
		s.must(http.MethodPut, "/activities", upd, nil)
		in2 := s.read(d)
		if !decimalEq(in2["amount"], "81") || in2["date"] != in["date"] || in2["comment"] != in["comment"] {
			t.Errorf("other side: amount %v, date %v → %v, notes %v → %v", in2["amount"], in["date"], in2["date"], in["comment"], in2["comment"])
		}
		if _, err := s.put(s.read(w), Raw{"notes": "moved", "status": "VOID"}); err != nil {
			t.Fatal(err)
		}
		if st := s.read(d)["status"]; st != "VOID" {
			t.Errorf("a status change did not travel: %v", st)
		}
	})

	t.Run("conversion: clears manual spending categories, marks both sides modified", func(t *testing.T) {
		s := session{t, c}
		w := s.create(withdrawal, cash, "2026-05-13", "40", "conv out", "F-CONV-OUT")
		d := s.create(deposit, other, "2026-05-13", "40", "conv in", "F-CONV-IN")
		s.assign(w["id"].(string), "spending_categories", "cat_shopping")
		var effects []Raw
		s.must(http.MethodPost, "/activities/convert-to-transfer/split-effects", Raw{"activityId": w["id"], "counterpartActivityId": d["id"]}, &effects)
		if len(effects) != 2 {
			t.Errorf("conversion review covers %d sides", len(effects))
		}
		s.must(http.MethodPost, "/activities/convert-to-transfer", Raw{"activityId": w["id"], "counterpartActivityId": d["id"]}, nil)
		var as []Raw
		s.must(http.MethodGet, "/spending/activities/"+w["id"].(string)+"/assignments", nil, &as)
		for _, x := range as {
			if x["categoryId"] == "cat_shopping" {
				t.Errorf("manual spending category kept by the conversion: %v", x)
			}
		}
		if s.read(d["id"].(string))["isUserModified"] != true || s.read(w["id"].(string))["isUserModified"] != true {
			t.Error("conversion did not mark both sides modified")
		}
	})

	t.Run("conversion review: a stale review refuses the conversion", func(t *testing.T) {
		s := session{t, c}
		w := s.create(withdrawal, cash, "2026-05-15", "60", "cv out", "F-CVR-OUT")
		d := s.create(deposit, other, "2026-05-15", "60", "cv in", "F-CVR-IN")
		req := Raw{"activityId": w["id"], "counterpartActivityId": d["id"]}
		var effects []Raw
		s.must(http.MethodPost, "/activities/convert-to-transfer/split-effects", req, &effects)
		if _, err := s.put(s.read(d["id"].(string)), Raw{"notes": "user edit"}); err != nil {
			t.Fatal(err)
		}
		req["splitReview"] = effects
		if err := s.call(http.MethodPost, "/activities/convert-to-transfer", req, nil); !refused(err) {
			t.Fatalf("a conversion reviewed before a user edit: %v", err)
		}
		if r := s.read(w["id"].(string)); r["activityType"] != withdrawal || r["sourceGroupId"] != nil {
			t.Fatalf("the refused conversion changed the row: %v %v", r["activityType"], r["sourceGroupId"])
		}
	})

	t.Run("linked pair: retyping one side is refused", func(t *testing.T) {
		s := session{t, c}
		w, _ := pair(s, "2026-05-16", "70", "F-RETYPE")
		out := s.read(w)
		if _, err := s.put(out, Raw{"notes": out["comment"], "activityType": withdrawal}); !refused(err) {
			t.Fatalf("retyping a linked side: %v", err)
		}
	})

	t.Run("delete: removes the whole linked group", func(t *testing.T) {
		s := session{t, c}
		w, d := pair(s, "2026-05-14", "50", "F-GRP")
		s.must(http.MethodDelete, "/activities/"+w, nil, nil)
		var resp struct {
			Data []Raw `json:"data"`
		}
		s.must(http.MethodPost, "/activities/search", Raw{"page": 0, "pageSize": 2, "activityIdFilter": []string{d}}, &resp)
		if len(resp.Data) != 0 {
			t.Fatalf("other side of the group survived: %v", resp.Data)
		}
	})
}
