package wealthfolio

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
)

// SpendingSettings is the response of GET /api/v1/spending/settings.
type SpendingSettings struct {
	Enabled             bool     `json:"enabled"`
	AccountIDs          []string `json:"accountIds"`
	ExcludedCategoryIDs []string `json:"excludedCategoryIds"`
}

// SpendingSettings returns which accounts Spending covers.
func (c *Client) SpendingSettings(ctx context.Context) (SpendingSettings, error) {
	var s SpendingSettings
	err := c.conn.Get(ctx, "/spending/settings", "", &s)
	return s, err
}

// Assignment sources (crates/core taxonomies): a user's choice, a rule's, or
// an import's.
const (
	SourceManual = "manual"
	SourceRule   = "rule"
	SourceImport = "import"
)

// Assignment is one category assigned to an activity.
type Assignment struct {
	TaxonomyID string `json:"taxonomyId"`
	CategoryID string `json:"categoryId"`
	Source     string `json:"source"`
}

// Extras is what Wealthfolio keeps about an activity outside its row:
// categories, splits and an event tag. None of them changes the row's
// updatedAt.
type Extras struct {
	// Known is true when Spending lists the activity: its extras are what
	// the fields below say.
	Known bool
	// OutsideSpending is true when Spending is off or the activity's account
	// is not in it. Wealthfolio refuses categories, splits and event tags
	// there, so the activity has none, unless they remain from a time its
	// account was in Spending, which cannot be read.
	OutsideSpending bool
	// When neither is true (an account in Spending whose search does not
	// list the activity), nothing is known about its extras.
	Assignments []Assignment
	Splits      int
	EventID     string
}

// UserData reports whether the extras hold something the user chose: a
// category not set by a rule, a split, or an event tag.
func (x Extras) UserData() bool {
	if x.Splits > 0 || x.EventID != "" {
		return true
	}
	for _, a := range x.Assignments {
		if a.Source != SourceRule {
			return true
		}
	}
	return false
}

// NoHiddenData reports whether the activity has no extras the sidecar
// cannot see: Spending lists them, or the activity is outside Spending.
func (x Extras) NoHiddenData() bool { return x.Known || x.OutsideSpending }

// cashTypes are the activity types the cash search can list.
var cashTypes = []string{TypeDeposit, TypeWithdrawal, TypeCredit, TypeTransferIn, TypeTransferOut}

// ActivityExtras returns the extras of each activity, given as a map from
// activity id to its account id.
func (c *Client) ActivityExtras(ctx context.Context, accounts map[string]string) (map[string]Extras, error) {
	out := make(map[string]Extras, len(accounts))
	if len(accounts) == 0 {
		return out, nil
	}
	settings, err := c.SpendingSettings(ctx)
	if err != nil {
		return nil, err
	}
	for id, account := range accounts {
		out[id] = Extras{OutsideSpending: !settings.Enabled || !slices.Contains(settings.AccountIDs, account)}
	}
	if !settings.Enabled {
		return out, nil
	}
	ids := slices.Sorted(maps.Keys(accounts))
	for chunk := range slices.Chunk(ids, SearchPageSize) {
		var resp struct {
			Items []struct {
				ID          string            `json:"id"`
				AccountID   string            `json:"accountId"`
				Assignments []Assignment      `json:"assignments"`
				Splits      []json.RawMessage `json:"splits"`
				EventID     *string           `json:"eventId"`
			} `json:"items"`
		}
		if err := c.conn.Query(ctx, "/spending/cash-activities/search", map[string]any{
			"activityIds": chunk, "activityTypes": cashTypes, "limit": len(chunk) + 1,
		}, &resp); err != nil {
			return nil, err
		}
		for _, it := range resp.Items {
			if _, asked := accounts[it.ID]; !asked || !slices.Contains(settings.AccountIDs, it.AccountID) {
				continue
			}
			x := Extras{Known: true, Assignments: it.Assignments, Splits: len(it.Splits)}
			if it.EventID != nil {
				x.EventID = *it.EventID
			}
			out[it.ID] = x
		}
	}
	return out, nil
}

// SplitEffect is Wealthfolio's preview of what a write does to one
// activity's splits. Sent back unchanged with the write, it makes the write
// conditional: Wealthfolio refuses it if the activity, its splits or its
// categories changed since, or if the write's effect differs.
type SplitEffect = map[string]any

// RemovedSplits is how many splits the previewed write deletes.
func RemovedSplits(effects []SplitEffect) int {
	n := 0
	for _, e := range effects {
		if f, ok := e["removedSplits"].(float64); ok {
			n += int(f)
		}
	}
	return n
}

// SplitEffects previews an update (a PUT /activities body). For one side of
// a linked transfer it covers both sides.
func (c *Client) SplitEffects(ctx context.Context, update map[string]any) ([]SplitEffect, error) {
	var out [][]SplitEffect
	if err := c.conn.Query(ctx, "/activities/split-effects", []map[string]any{update}, &out); err != nil {
		return nil, err
	}
	if len(out) != 1 {
		return nil, fmt.Errorf("wealthfolio split effects: %d results for one update", len(out))
	}
	return out[0], nil
}

// ConvertSplitEffects previews converting a withdrawal and a deposit into a
// linked transfer.
func (c *Client) ConvertSplitEffects(ctx context.Context, withdrawalID, depositID string) ([]SplitEffect, error) {
	var out []SplitEffect
	err := c.conn.Query(ctx, "/activities/convert-to-transfer/split-effects",
		map[string]string{"activityId": withdrawalID, "counterpartActivityId": depositID}, &out)
	return out, err
}

// GetActivityRaw re-reads one activity by id, as Wealthfolio returns it (every
// field, known to the sidecar or not) and decoded. It returns ErrNotFound if
// the activity no longer exists or its account is archived.
func (c *Client) GetActivityRaw(ctx context.Context, id string) (map[string]any, *ActivityDetails, error) {
	var resp struct {
		Data []json.RawMessage `json:"data"`
	}
	req := SearchRequest{PageSize: 2, ActivityIDFilter: []string{id}, Sort: &SortSpec{ID: "date"}}
	if err := c.conn.Query(ctx, "/activities/search", req, &resp); err != nil {
		return nil, nil, err
	}
	for _, b := range resp.Data {
		var d ActivityDetails
		if err := json.Unmarshal(b, &d); err != nil {
			return nil, nil, fmt.Errorf("activity %s: %w", id, err)
		}
		if d.ID != id {
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal(b, &raw); err != nil {
			return nil, nil, fmt.Errorf("activity %s: %w", id, err)
		}
		return raw, &d, nil
	}
	return nil, nil, fmt.Errorf("activity %s: %w", id, ErrNotFound)
}
