package wealthfolio

import (
	"testing"
	"time"
)

func TestLocalDay(t *testing.T) {
	paris, _ := time.LoadLocation("Europe/Paris")
	ny, _ := time.LoadLocation("America/New_York")
	cases := []struct {
		date string
		loc  *time.Location
		want string
	}{
		{"2026-11-15T23:00:00Z", paris, "2026-11-16"},
		{"2026-11-15T23:00:00+00:00", paris, "2026-11-16"},
		{"2026-06-14T22:00:00Z", paris, "2026-06-15"},
		{"2026-11-16T00:00:00+00:00", paris, "2026-11-16"},
		{"2026-11-16T00:00:00Z", ny, "2026-11-16"},
		{"2026-11-16T05:00:00Z", ny, "2026-11-16"},
		{"2026-11-16", paris, "2026-11-16"},
		{"2026-11-16 garbage", paris, "2026-11-16"},
		{"bad", paris, ""},
		{"2026-11-15T23:00:00Z", nil, "2026-11-15"},
	}
	for _, c := range cases {
		if got := LocalDay(c.date, c.loc); got != c.want {
			t.Errorf("LocalDay(%q, %v) = %q, want %q", c.date, c.loc, got, c.want)
		}
	}
}
