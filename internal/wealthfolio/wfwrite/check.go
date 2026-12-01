package wfwrite

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"time"

	"github.com/shopspring/decimal"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// volatile are the row keys a write may change without changing what the
// activity says: timestamps, the modified flag, running balances, and values
// joined from the account or the asset.
var volatile = map[string]bool{"updatedAt": true, "isUserModified": true, "cashBalance": true, "cashBalanceCurrency": true,
	"cashBalanceScope": true, "accountName": true, "accountCurrency": true, "assetName": true, "assetSymbol": true,
	"assetQuoteCcy": true, "assetPricingMode": true, "assetContractMultiplier": true, "exchangeMic": true, "instrumentType": true}

// keyField is the field that covers each row key a write may change. Any
// other key, a key the sidecar does not know included, must stay as it is.
var keyField = map[string]Field{"comment": Notes, "date": Date, "amount": Amount, "activityType": Type, "subtype": Type,
	"status": Status, "needsReview": review, "sourceGroupId": Link}

// owned is the part of a row that says what the activity is: every key but
// the volatile ones and the sidecar's own metadata.
func owned(raw map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range raw {
		if volatile[k] {
			continue
		}
		if k == "metadata" {
			md, _ := v.(map[string]any)
			rest := map[string]any{}
			for mk, mv := range md {
				if mk != "enableBanking" {
					rest[mk] = mv
				}
			}
			v = rest
		}
		out[k] = v
	}
	return normalJSON(out).(map[string]any)
}

func equalValue(k string, a, b any) bool {
	if k == "amount" {
		as, _ := a.(string)
		bs, _ := b.(string)
		x, err1 := decimal.NewFromString(as)
		y, err2 := decimal.NewFromString(bs)
		if err1 == nil && err2 == nil {
			return x.Equal(y)
		}
	}
	return reflect.DeepEqual(normalJSON(a), normalJSON(b))
}

// changedKeys lists the owned keys whose values differ between two rows.
func changedKeys(before, after map[string]any) []string {
	a, b := owned(before), owned(after)
	var out []string
	for k := range a {
		if !equalValue(k, a[k], b[k]) {
			out = append(out, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok && b[k] != nil {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// violations lists what a write changed on an activity beyond perm.
func violations(before, after map[string]any, perm fields) []string {
	var out []string
	for _, k := range changedKeys(before, after) {
		if k == "metadata" && perm[Link] {
			continue // a conversion marks the transfer flow
		}
		if f, ok := keyField[k]; !ok || !perm[f] {
			out = append(out, k)
		}
	}
	return out
}

// sentChanges lists the fields an update body changes on the row it was
// built from.
func sentChanges(body, before map[string]any) fields {
	out := fields{}
	for k, f := range map[string]Field{"notes": Notes, "activityDate": Date, "amount": Amount, "activityType": Type, "status": Status} {
		if v, ok := body[k]; ok && !equalValue(rowKey[k], v, before[rowKey[k]]) {
			out[f] = true
		}
	}
	return out
}

// reach is what an update may change on each row it affects: on the row it
// was sent for, the fields it changes; on the other side of a linked
// transfer, the status and amount Wealthfolio carries over. Anything else
// that changed was changed by someone else.
func reach(sent fields, primary bool) fields {
	if primary {
		return sent
	}
	out := fields{}
	for _, f := range []Field{Status, Amount} {
		if sent[f] {
			out[f] = true
		}
	}
	if sent[Status] {
		out[review] = true
	}
	return out
}

// checkUpdate is a check of an update request independent of the code that
// built it: every field is either as re-read or a permitted change, no other
// field is sent, the metadata patch holds only the sidecar's object, and the
// review shows no split removal unless permitted.
func checkUpdate(body map[string]any, v *view, perm fields, loc *time.Location) error {
	allowed := map[string]bool{"metadata": true, "splitReview": true}
	for k := range rowKey {
		allowed[k] = true
	}
	for k := range body {
		if !allowed[k] {
			return fmt.Errorf("field %q is not sent by any write", k)
		}
	}
	for _, k := range append(append([]string{}, required...), clearedWhenOmitted...) {
		if _, ok := body[k]; !ok {
			return fmt.Errorf("field %q missing", k)
		}
	}
	same := func(k string) bool { return equalValue(rowKey[k], body[k], v.raw[rowKey[k]]) }
	for _, k := range []string{"id", "accountId", "currency"} {
		if !same(k) {
			return fmt.Errorf("%s would change", k)
		}
	}
	type rule struct {
		key   string
		field Field
	}
	for _, r := range []rule{{"activityType", Type}, {"notes", Notes}} {
		if !same(r.key) && !perm[r.field] {
			return fmt.Errorf("%s would change", r.key)
		}
	}
	if !same("activityDate") {
		day, _ := body["activityDate"].(string)
		if !perm[Date] || len(day) != 10 || wf.LocalDay(v.act.Date, loc) == day {
			return fmt.Errorf("activityDate would change")
		}
	}
	for _, r := range []rule{{"amount", Amount}, {"status", Status}} {
		if _, sent := body[r.key]; sent && (!perm[r.field] || same(r.key)) {
			return fmt.Errorf("%s sent without a permitted change", r.key)
		}
	}
	md, _ := body["metadata"].(string)
	var patch map[string]any
	if err := json.Unmarshal([]byte(md), &patch); err != nil || len(patch) != 1 || patch["enableBanking"] == nil {
		return fmt.Errorf("metadata patch %q is not only the sidecar's", md)
	}
	effects, _ := body["splitReview"].([]wf.SplitEffect)
	if effects == nil {
		return fmt.Errorf("no split review")
	}
	if n := wf.RemovedSplits(effects); n > 0 && !perm[Splits] {
		return fmt.Errorf("would remove %d splits", n)
	}
	return nil
}
