// Package wealthfolio is a client for the Wealthfolio server REST API (v3.13+),
// limited to what the sidecar needs (DESIGN.md §8).
package wealthfolio

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/internal/transport"
)

// MinVersion is the oldest supported Wealthfolio server version (sourceRecordId
// idempotency on activities, check-duplicates returning ids).
const MinVersion = "3.13.0"

const (
	// SearchPageSize is the page size used by the paginated reader.
	SearchPageSize = 200
	// checkDuplicatesChunk keeps check-duplicates bodies far below the 2 MB limit.
	checkDuplicatesChunk = 500
)

// Options configures a Client.
type Options = transport.Options

// Client talks to one Wealthfolio server with one login session. It is safe for
// concurrent use, but Wealthfolio keeps a single profile grant per login
// session, so callers should work on one profile at a time (UseProfile).
type Client struct {
	conn *transport.Conn
}

// New creates a client. It performs no network calls.
func New(opts Options) (*Client, error) {
	conn, err := transport.New(opts)
	if err != nil {
		return nil, err
	}
	return &Client{conn: conn}, nil
}

// FromConn returns a client on an existing connection, sharing its session.
func FromConn(conn *transport.Conn) *Client { return &Client{conn: conn} }

// SetProfileProofs replaces the lock passwords of lock-enabled profiles, by
// profile name.
func (c *Client) SetProfileProofs(proofs map[string]string) { c.conn.SetProfileProofs(proofs) }

// HasProfileProof reports whether a lock password is set for a profile name.
func (c *Client) HasProfileProof(name string) bool { return c.conn.HasProfileProof(name) }

// AuthStatus returns whether the server requires a password.
func (c *Client) AuthStatus(ctx context.Context) (AuthStatus, error) { return c.conn.AuthStatus(ctx) }

// Login authenticates with the configured password. Against a server without
// authentication it only checks that no password is required. Wealthfolio
// rate-limits logins (burst 5, then 1 per 12 s per IP), so callers should log
// in once per run.
func (c *Client) Login(ctx context.Context) error { return c.conn.Login(ctx) }

// VerifyPassword checks a candidate password against Wealthfolio's login
// endpoint without touching the client's own session.
func (c *Client) VerifyPassword(ctx context.Context, password string) (bool, error) {
	return c.conn.VerifyPassword(ctx, password)
}

// ProfileState lists profiles and the current grant of this login session.
func (c *Client) ProfileState(ctx context.Context) (ProfileState, error) {
	return c.conn.ProfileState(ctx)
}

// UseProfile selects the profile subsequent calls act on ("" = the server's
// default, which only works with a single unlocked profile). The grant is
// obtained lazily and renewed on 423.
func (c *Client) UseProfile(profileID string) { c.conn.UseProfile(profileID) }

// --- server info --------------------------------------------------------------

// AppInfo returns the server version.
func (c *Client) AppInfo(ctx context.Context) (AppInfo, error) {
	var info AppInfo
	err := c.conn.Get(ctx, "/app/info", "", &info)
	return info, err
}

// CheckVersion returns an error if the server is older than MinVersion.
func (c *Client) CheckVersion(ctx context.Context) (string, error) {
	info, err := c.AppInfo(ctx)
	if err != nil {
		return "", err
	}
	if CompareVersions(info.Version, MinVersion) < 0 {
		return info.Version, fmt.Errorf("wealthfolio %s is not supported: version %s or later is required", info.Version, MinVersion)
	}
	return info.Version, nil
}

// CompareVersions compares dotted numeric versions ("3.13.0", "v3.14");
// pre-release suffixes are ignored.
func CompareVersions(a, b string) int {
	pa, pb := versionParts(a), versionParts(b)
	for i := range max(len(pa), len(pb)) {
		var x, y int
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

func versionParts(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	v, _, _ = strings.Cut(v, "-")
	v, _, _ = strings.Cut(v, "+")
	var out []int
	for p := range strings.SplitSeq(v, ".") {
		n, err := strconv.Atoi(p)
		if err != nil {
			n = 0
		}
		out = append(out, n)
	}
	return out
}

// Healthz checks the unauthenticated health endpoint.
func (c *Client) Healthz(ctx context.Context) error { return c.conn.Healthz(ctx) }

// --- accounts -----------------------------------------------------------------

// Accounts lists the accounts of the current profile.
func (c *Client) Accounts(ctx context.Context, includeArchived bool) ([]Account, error) {
	var accts []Account
	q := ""
	if includeArchived {
		q = "includeArchived=true"
	}
	err := c.conn.Get(ctx, "/accounts", q, &accts)
	return accts, err
}

// --- activities ---------------------------------------------------------------

// TransferConvertVersion is the first Wealthfolio release with
// POST /activities/convert-to-transfer.
const TransferConvertVersion = "3.13.1"

// SupportsTransferConvert reports whether a server version has ConvertToTransfer.
func SupportsTransferConvert(version string) bool {
	return CompareVersions(version, TransferConvertVersion) >= 0
}

// SearchActivities returns one page of results.
func (c *Client) SearchActivities(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	var out SearchResponse
	if err := c.conn.Query(ctx, "/activities/search", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SearchAll reads every page of a search, always in the stable date order, and
// fails if the total changes or rows are missing (concurrent writes).
func (c *Client) SearchAll(ctx context.Context, req SearchRequest) ([]ActivityDetails, error) {
	if req.Sort == nil || req.Sort.ID != "date" {
		desc := req.Sort != nil && req.Sort.Desc
		req.Sort = &SortSpec{ID: "date", Desc: desc}
	}
	if req.PageSize <= 0 {
		req.PageSize = SearchPageSize
	}
	var all []ActivityDetails
	seen := map[string]bool{}
	total := -1
	for page := 0; ; page++ {
		req.Page = page
		resp, err := c.SearchActivities(ctx, req)
		if err != nil {
			return nil, err
		}
		if total < 0 {
			total = resp.Meta.TotalRowCount
		} else if resp.Meta.TotalRowCount != total {
			return nil, fmt.Errorf("wealthfolio activities changed during pagination (%d → %d rows); retry", total, resp.Meta.TotalRowCount)
		}
		for _, row := range resp.Data {
			if !seen[row.ID] {
				seen[row.ID] = true
				all = append(all, row)
			}
		}
		if len(resp.Data) < req.PageSize || len(all) >= total {
			break
		}
	}
	if len(all) != total {
		return nil, fmt.Errorf("wealthfolio search returned %d distinct rows, expected %d; retry", len(all), total)
	}
	return all, nil
}

// GetActivity re-reads one activity by id; it returns ErrNotFound if it no
// longer exists (or its account is archived).
func (c *Client) GetActivity(ctx context.Context, id string) (*ActivityDetails, error) {
	resp, err := c.SearchActivities(ctx, SearchRequest{PageSize: 2, ActivityIDFilter: []string{id}, Sort: &SortSpec{ID: "date"}})
	if err != nil {
		return nil, err
	}
	for i := range resp.Data {
		if resp.Data[i].ID == id {
			return &resp.Data[i], nil
		}
	}
	return nil, fmt.Errorf("activity %s: %w", id, ErrNotFound)
}

// CheckDuplicates returns, for each key that already exists in the current
// profile (any account, archived included), the id of the activity holding it.
func (c *Client) CheckDuplicates(ctx context.Context, keys []string) (map[string]string, error) {
	out := map[string]string{}
	for start := 0; start < len(keys); start += checkDuplicatesChunk {
		end := min(start+checkDuplicatesChunk, len(keys))
		var resp struct {
			Duplicates map[string]string `json:"duplicates"`
		}
		err := c.conn.Query(ctx, "/activities/import/check-duplicates", map[string][]string{"idempotencyKeys": keys[start:end]}, &resp)
		if err != nil {
			return nil, err
		}
		for k, v := range resp.Duplicates {
			out[k] = v
		}
	}
	return out, nil
}
