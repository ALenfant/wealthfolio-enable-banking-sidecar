package enablebanking

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// APIError is a non-2xx Enable Banking response. EB recommends basing logic on
// the error code, not the HTTP status (DESIGN.md §5.6).
type APIError struct {
	Method  string
	Path    string // without query string (may contain account uids, no secrets)
	Status  int
	Code    string // EB "error" field, e.g. EXPIRED_SESSION
	Message string // EB "message"; may repeat the bank's text
	Detail  string // EB "detail" (string or compact JSON), or the raw body when not JSON
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("enable banking %s %s: HTTP %d", e.Method, e.Path, e.Status)
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	if e.Detail != "" {
		s += " (" + e.Detail + ")"
	}
	return s
}

// Sentinel conditions (errors.Is).
var (
	// ErrSessionInvalid: the consent expired, was revoked or closed; re-authorise.
	ErrSessionInvalid = errors.New("enable banking: session expired, revoked or closed")
	// ErrRateLimited: the bank's (background) request limit was reached; back off ~6 h.
	ErrRateLimited = errors.New("enable banking: rate limited")
	// ErrPSUHeaders: PSU headers missing or invalid for this bank.
	ErrPSUHeaders = errors.New("enable banking: PSU headers rejected")
	// ErrWrongPeriod: the requested transaction period is not available.
	ErrWrongPeriod = errors.New("enable banking: wrong transactions period")
	// ErrASPSP: transient bank-side error; retry later.
	ErrASPSP = errors.New("enable banking: bank error")
	// ErrUnauthorized: JWT rejected (wrong key, app id, or clock).
	ErrUnauthorized = errors.New("enable banking: application not authorised")
)

// Is maps error codes onto the sentinels.
func (e *APIError) Is(target error) bool {
	switch target {
	case ErrSessionInvalid:
		switch e.Code {
		case "EXPIRED_SESSION", "REVOKED_SESSION", "CLOSED_SESSION", "SESSION_DOES_NOT_EXIST":
			return true
		}
	case ErrRateLimited:
		return e.Code == "ASPSP_RATE_LIMIT_EXCEEDED" || (e.Code == "" && e.Status == http.StatusTooManyRequests)
	case ErrPSUHeaders:
		return e.Code == "PSU_HEADER_NOT_PROVIDED" || e.Code == "PSU_HEADER_INVALID"
	case ErrWrongPeriod:
		return e.Code == "WRONG_TRANSACTIONS_PERIOD"
	case ErrASPSP:
		return e.Code == "ASPSP_ERROR" || e.Code == "ASPSP_TIMEOUT"
	case ErrUnauthorized:
		return e.Status == http.StatusUnauthorized && e.Code != "EXPIRED_SESSION" &&
			e.Code != "REVOKED_SESSION" && e.Code != "CLOSED_SESSION"
	}
	return false
}

func parseAPIError(method, path string, status int, body []byte) *APIError {
	e := &APIError{Method: method, Path: path, Status: status}
	var b struct {
		Message string          `json:"message"`
		Error   string          `json:"error"`
		Detail  json.RawMessage `json:"detail"`
	}
	if json.Unmarshal(body, &b) == nil {
		e.Code, e.Message = b.Error, b.Message
		var str string
		switch {
		case len(b.Detail) == 0 || string(b.Detail) == "null":
		case json.Unmarshal(b.Detail, &str) == nil:
			e.Detail = str
		default:
			e.Detail = string(b.Detail)
		}
	} else {
		e.Detail = strings.TrimSpace(string(body))
	}
	e.Message, e.Detail = clip(e.Message, 500), clip(e.Detail, 500)
	return e
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// PaginationError reports an unsafe continuation sequence. Nothing from the
// fetch must be written (DESIGN.md §6.2).
type PaginationError struct {
	Reason string
	Pages  int
}

func (e *PaginationError) Error() string {
	return fmt.Sprintf("enable banking: unsafe pagination after %d page(s): %s; no transactions imported", e.Pages, e.Reason)
}
