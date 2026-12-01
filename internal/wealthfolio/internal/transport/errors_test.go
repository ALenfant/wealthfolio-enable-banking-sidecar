package transport

import (
	"errors"
	"strings"
	"testing"
)

func TestParseAPIError(t *testing.T) {
	e := ParseAPIError("POST", "/x", 409, []byte(`{"code":409,"errorCode":"DUPLICATE_ACTIVITY","message":"A matching activity already exists"}`))
	if !errors.Is(e, ErrDuplicate) || e.ErrorCode != "DUPLICATE_ACTIVITY" {
		t.Fatalf("%+v", e)
	}
	e = ParseAPIError("POST", "/profiles/x", 423, []byte("PROFILE_LOCKED: Preserve the public Host header"))
	if !errors.Is(e, ErrProfileLocked) || e.ErrorCode != "PROFILE_LOCKED" {
		t.Fatalf("%+v", e)
	}
	e = ParseAPIError("GET", "/y", 500, []byte(strings.Repeat("x", 1000)))
	if len(e.Message) > maxErrorMessage+4 {
		t.Fatalf("message not truncated: %d", len(e.Message))
	}
}
