package wfcontract

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// shape describes a JSON object as its sorted "key:type" list.
func shape(v any) []string {
	obj, ok := v.(map[string]any)
	if !ok {
		return []string{fmt.Sprintf("<%T>", v)}
	}
	var out []string
	for k, x := range obj {
		t := "null"
		switch x.(type) {
		case string:
			t = "string"
		case float64:
			t = "number"
		case bool:
			t = "bool"
		case []any:
			t = "array"
		case map[string]any:
			t = "object"
		}
		out = append(out, k+":"+t)
	}
	sort.Strings(out)
	return out
}

// Shapes returns the shapes of the Wealthfolio responses the sidecar reads,
// produced on the server c is connected to.
func Shapes(t *testing.T, c *Client) map[string][]string {
	t.Helper()
	s := session{t, c}
	cash, other := s.account("Schema"), s.account("Schema 2")
	var settings Raw
	s.must(http.MethodPut, "/spending/settings", Raw{"enabled": true, "accountIds": []string{cash, other}}, &settings)
	created := s.create("DEPOSIT", cash, "2026-06-01", "25", "schema", "S-1")
	id := created["id"].(string)
	s.assign(id, "income_sources", "cat_income_other")
	row := s.read(id)
	upd := Raw{"id": id, "accountId": cash, "activityType": row["activityType"], "activityDate": row["date"], "currency": "EUR", "notes": "schema"}
	var effects [][]Raw
	s.must(http.MethodPost, "/activities/split-effects", []Raw{upd}, &effects)
	var updated Raw
	s.must(http.MethodPut, "/activities", upd, &updated)
	// Read before the splits: splits replace the activity's single category.
	var assignments []Raw
	s.must(http.MethodGet, "/spending/activities/"+id+"/assignments", nil, &assignments)
	var splits []Raw
	s.must(http.MethodPut, "/spending/activities/"+id+"/splits", []Raw{
		{"taxonomyId": "income_sources", "categoryId": "cat_income_other", "amount": "25"}}, &splits)
	var search struct {
		Items []Raw `json:"items"`
	}
	s.must(http.MethodPost, "/spending/cash-activities/search", Raw{"activityIds": []string{id},
		"activityTypes": []string{"DEPOSIT", "WITHDRAWAL", "TRANSFER_IN", "TRANSFER_OUT"}, "limit": 10}, &search)
	w := s.create("WITHDRAWAL", cash, "2026-06-02", "30", "out", "S-2")
	d := s.create("DEPOSIT", other, "2026-06-02", "30", "in", "S-3")
	var converted Raw
	s.must(http.MethodPost, "/activities/convert-to-transfer", Raw{"activityId": w["id"], "counterpartActivityId": d["id"]}, &converted)
	if len(effects) != 1 || len(effects[0]) != 1 || len(splits) != 1 || len(assignments) != 1 || len(search.Items) != 1 {
		t.Fatalf("setup: %d effects, %d splits, %d assignments, %d items", len(effects), len(splits), len(assignments), len(search.Items))
	}
	return map[string][]string{
		"activity (search row)":       shape(row),
		"activity (create response)":  shape(created),
		"activity (update response)":  shape(updated),
		"conversion response":         shape(converted),
		"conversion response side":    shape(converted["transferOut"]),
		"split effect":                shape(effects[0][0]),
		"spending settings":           shape(settings),
		"category assignment":         shape(assignments[0]),
		"split":                       shape(splits[0]),
		"cash activity (search item)": shape(search.Items[0]),
	}
}

// SchemaFile is where the shapes recorded for version are kept.
func SchemaFile(dir, version string) string {
	return filepath.Join(dir, "testdata", "wf-schema", version+".json")
}

// CheckSchema compares got with the shapes recorded in file, failing on any
// new, removed or retyped field. With WFEB_SCHEMA_UPDATE=1 it records got.
func CheckSchema(t *testing.T, got map[string][]string, file string) {
	t.Helper()
	if os.Getenv("WFEB_SCHEMA_UPDATE") == "1" {
		b, _ := json.MarshalIndent(got, "", "  ")
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("recorded %s", file)
		return
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("no recorded schema %s (%v): review the differences with the last verified version, "+
			"then record it with WFEB_SCHEMA_UPDATE=1", file, err)
	}
	var want map[string][]string
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	for name, keys := range got {
		if diff := keyDiff(want[name], keys); diff != "" {
			t.Errorf("%s differs from %s:\n%s", name, file, diff)
		}
	}
}

// keyDiff lists the entries only in want (-) or only in got (+).
func keyDiff(want, got []string) string {
	in := func(xs []string, x string) bool {
		i := sort.SearchStrings(xs, x)
		return i < len(xs) && xs[i] == x
	}
	out := ""
	for _, k := range want {
		if !in(got, k) {
			out += "  - " + k + "\n"
		}
	}
	for _, k := range got {
		if !in(want, k) {
			out += "  + " + k + "\n"
		}
	}
	return out
}
