package wealthfolio

import "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/internal/transport"

// JSON shapes of the Wealthfolio v3.13 REST API (DESIGN.md §8). Field names and
// semantics are taken from inspirations/wealthfolio (apps/server, crates/core).
// Decimals are kept as strings: the server serialises them as strings and the
// sync engine parses them with an exact decimal type.

// Activity statuses (crates/core/src/activities/activities_model.rs ActivityStatus).
const (
	StatusPosted  = "POSTED"
	StatusPending = "PENDING"
	StatusDraft   = "DRAFT"
	StatusVoid    = "VOID"
)

// Account types and tracking modes used by the sidecar.
const (
	AccountTypeCash       = "CASH"
	AccountTypeCreditCard = "CREDIT_CARD"

	TrackingTransactions = "TRANSACTIONS"
	TrackingHoldings     = "HOLDINGS"
	TrackingNotSet       = "NOT_SET"
)

// Activity types used by the sidecar.
const (
	TypeDeposit     = "DEPOSIT"
	TypeWithdrawal  = "WITHDRAWAL"
	TypeCredit      = "CREDIT"
	TypeTransferIn  = "TRANSFER_IN"
	TypeTransferOut = "TRANSFER_OUT"
)

// AuthStatus is the response of GET /api/v1/auth/status.
type AuthStatus = transport.AuthStatus

// AppInfo is the response of GET /api/v1/app/info.
type AppInfo struct {
	Version string `json:"version"`
}

// Profile is one Wealthfolio profile.
type Profile = transport.Profile

// ProfileSession is a profile grant; ScopeID goes in the x-wf-profile-scope header.
type ProfileSession = transport.ProfileSession

// ProfileState is the response of POST /api/v1/profiles/get_profile_state.
type ProfileState = transport.ProfileState

// Account is one element of GET /api/v1/accounts (apps/server/src/models.rs).
type Account struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	AccountType   string  `json:"accountType"`
	Group         *string `json:"group"`
	Currency      string  `json:"currency"`
	IsDefault     bool    `json:"isDefault"`
	IsActive      bool    `json:"isActive"`
	IsArchived    bool    `json:"isArchived"`
	TrackingMode  string  `json:"trackingMode"`
	AccountNumber *string `json:"accountNumber"`
}

// NewActivity is the body of POST /api/v1/activities. Metadata is a
// JSON-encoded string (NewActivity.metadata: Option<String>).
type NewActivity struct {
	AccountID      string  `json:"accountId"`
	ActivityType   string  `json:"activityType"`
	ActivityDate   string  `json:"activityDate"` // YYYY-MM-DD
	Amount         string  `json:"amount"`
	Currency       string  `json:"currency"`
	Status         string  `json:"status,omitempty"`
	Notes          *string `json:"notes,omitempty"`
	SourceSystem   string  `json:"sourceSystem,omitempty"`
	SourceRecordID string  `json:"sourceRecordId,omitempty"`
	IdempotencyKey string  `json:"idempotencyKey,omitempty"`
	Metadata       string  `json:"metadata,omitempty"`
	NeedsReview    *bool   `json:"needsReview,omitempty"`
}

// ActivityUpdate is the body of PUT /api/v1/activities. ID, AccountID,
// ActivityType, ActivityDate and Currency are required. Omitted Amount and
// Status are kept by the server; omitted Notes are CLEARED (always send them);
// Metadata is shallow-merged over the stored object.
type ActivityUpdate struct {
	ID           string  `json:"id"`
	AccountID    string  `json:"accountId"`
	ActivityType string  `json:"activityType"`
	ActivityDate string  `json:"activityDate"`
	Currency     string  `json:"currency"`
	Amount       *string `json:"amount,omitempty"`
	Status       string  `json:"status,omitempty"`
	Notes        *string `json:"notes"` // always sent; null clears
	Metadata     string  `json:"metadata,omitempty"`
}

// Activity is the response of create/update/delete (crates/core Activity).
type Activity struct {
	ID             string         `json:"id"`
	AccountID      string         `json:"accountId"`
	ActivityType   string         `json:"activityType"`
	Status         string         `json:"status"`
	ActivityDate   string         `json:"activityDate"` // RFC 3339
	Amount         *string        `json:"amount"`
	Currency       string         `json:"currency"`
	Notes          *string        `json:"notes"`
	Metadata       map[string]any `json:"metadata"`
	SourceSystem   *string        `json:"sourceSystem"`
	SourceRecordID *string        `json:"sourceRecordId"`
	SourceGroupID  *string        `json:"sourceGroupId"`
	IdempotencyKey *string        `json:"idempotencyKey"`
	IsUserModified bool           `json:"isUserModified"`
	CreatedAt      string         `json:"createdAt"`
	UpdatedAt      string         `json:"updatedAt"`
}

// SortSpec selects the search order. Only "date" is a total order (activity
// date, created_at, id), so the reader always uses it.
type SortSpec struct {
	ID   string `json:"id"`
	Desc bool   `json:"desc"`
}

// SearchRequest is the body of POST /api/v1/activities/search.
type SearchRequest struct {
	Page                int       `json:"page"`     // 0-based
	PageSize            int       `json:"pageSize"` // required, unclamped
	AccountIDFilter     []string  `json:"accountIdFilter,omitempty"`
	ActivityIDFilter    []string  `json:"activityIdFilter,omitempty"`
	DateFrom            string    `json:"dateFrom,omitempty"` // YYYY-MM-DD, user timezone
	DateTo              string    `json:"dateTo,omitempty"`   // inclusive, user timezone
	Sort                *SortSpec `json:"sort,omitempty"`
	IncludeCashBalances bool      `json:"includeCashBalances,omitempty"`
}

// ActivityDetails is one search result row. Notes are named "comment" here.
type ActivityDetails struct {
	ID                  string         `json:"id"`
	AccountID           string         `json:"accountId"`
	ActivityType        string         `json:"activityType"`
	Status              string         `json:"status"`
	Date                string         `json:"date"` // RFC 3339
	Amount              *string        `json:"amount"`
	Currency            string         `json:"currency"`
	Comment             *string        `json:"comment"`
	Metadata            map[string]any `json:"metadata"`
	SourceSystem        *string        `json:"sourceSystem"`
	SourceRecordID      *string        `json:"sourceRecordId"`
	SourceGroupID       *string        `json:"sourceGroupId"` // linked transfers: deleting one deletes the group
	IdempotencyKey      *string        `json:"idempotencyKey"`
	IsUserModified      bool           `json:"isUserModified"`
	UpdatedAt           string         `json:"updatedAt"`
	CashBalance         *string        `json:"cashBalance"`
	CashBalanceCurrency *string        `json:"cashBalanceCurrency"`
	CashBalanceScope    *string        `json:"cashBalanceScope"` // "ROW" or "DAY"
}

// SearchResponse is the response of POST /api/v1/activities/search.
type SearchResponse struct {
	Data []ActivityDetails `json:"data"`
	Meta struct {
		TotalRowCount int `json:"totalRowCount"`
	} `json:"meta"`
}
