package transport

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// APIError is a non-2xx response from Wealthfolio. Bodies are never logged in
// full: Wealthfolio's public errors are generic, but profile errors are plain
// text and other components may echo data.
type APIError struct {
	Method    string
	Path      string
	Status    int
	ErrorCode string // e.g. DUPLICATE_ACTIVITY, PROFILE_LOCKED (may be empty)
	Message   string // server-provided public message (truncated)
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("wealthfolio %s %s: HTTP %d", e.Method, e.Path, e.Status)
	if e.ErrorCode != "" {
		msg += " " + e.ErrorCode
	}
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg
}

// Sentinel conditions, matched with errors.Is.
var (
	ErrDuplicate     = errors.New("wealthfolio: duplicate activity")
	ErrUnauthorized  = errors.New("wealthfolio: unauthorized")
	ErrProfileLocked = errors.New("wealthfolio: profile locked or stale")
	ErrNotFound      = errors.New("wealthfolio: not found")
	ErrRateLimited   = errors.New("wealthfolio: rate limited")
)

// Is maps API errors onto the sentinels.
func (e *APIError) Is(target error) bool {
	switch target {
	case ErrDuplicate:
		return e.Status == http.StatusConflict && e.ErrorCode == "DUPLICATE_ACTIVITY"
	case ErrUnauthorized:
		return e.Status == http.StatusUnauthorized
	case ErrProfileLocked:
		return e.Status == http.StatusLocked
	case ErrNotFound:
		return e.Status == http.StatusNotFound
	case ErrRateLimited:
		return e.Status == http.StatusTooManyRequests
	}
	return false
}

const maxErrorMessage = 200

// ParseAPIError builds an APIError from a response body: JSON
// {"code","errorCode","message"} for most routes, plain text for profile routes
// (e.g. "PROFILE_LOCKED: ...").
func ParseAPIError(method, path string, status int, body []byte) *APIError {
	e := &APIError{Method: method, Path: path, Status: status}
	var jb struct {
		ErrorCode string `json:"errorCode"`
		Message   string `json:"message"`
	}
	if json.Unmarshal(body, &jb) == nil && (jb.ErrorCode != "" || jb.Message != "") {
		e.ErrorCode, e.Message = jb.ErrorCode, jb.Message
	} else {
		text := strings.TrimSpace(string(body))
		if code, rest, ok := strings.Cut(text, ":"); ok && isUpperCode(code) {
			e.ErrorCode, e.Message = code, strings.TrimSpace(rest)
		} else if isUpperCode(text) {
			e.ErrorCode = text
		} else {
			e.Message = text
		}
	}
	if len(e.Message) > maxErrorMessage {
		e.Message = e.Message[:maxErrorMessage] + "…"
	}
	return e
}

func isUpperCode(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if (r < 'A' || r > 'Z') && r != '_' && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}
