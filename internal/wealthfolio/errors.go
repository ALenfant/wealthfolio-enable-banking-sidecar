package wealthfolio

import "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/internal/transport"

// APIError is a non-2xx response from Wealthfolio.
type APIError = transport.APIError

// DuplicateError reports that an activity with the same idempotency key
// already exists (in any account of the current profile).
type DuplicateError struct {
	Key        string
	ActivityID string
}

func (e *DuplicateError) Error() string {
	return "wealthfolio: duplicate activity (existing id " + e.ActivityID + ")"
}

// Is makes errors.Is(err, ErrDuplicate) true.
func (e *DuplicateError) Is(target error) bool { return target == ErrDuplicate }

// Sentinel conditions, matched with errors.Is.
var (
	ErrDuplicate     = transport.ErrDuplicate
	ErrUnauthorized  = transport.ErrUnauthorized
	ErrProfileLocked = transport.ErrProfileLocked
	ErrNotFound      = transport.ErrNotFound
	ErrRateLimited   = transport.ErrRateLimited
)
