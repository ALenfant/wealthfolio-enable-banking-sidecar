package wealthfolio

import "time"

// LocalDay returns the calendar day (YYYY-MM-DD) of an activity date in loc.
// Wealthfolio's UI and CSV import store a day as local midnight in UTC
// (Paris 2026-11-16 is 2026-11-15T23:00:00Z), while date-only writes such as
// the sidecar's are stored at 00:00:00 UTC and keep their UTC date. A nil loc
// means UTC. It returns "" when date has no day.
func LocalDay(date string, loc *time.Location) string {
	t, err := time.Parse(time.RFC3339, date)
	if err != nil {
		if len(date) >= 10 {
			if _, err := time.Parse(time.DateOnly, date[:10]); err == nil {
				return date[:10]
			}
		}
		return ""
	}
	t = t.UTC()
	if loc == nil || (t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0) {
		return t.Format(time.DateOnly)
	}
	return t.In(loc).Format(time.DateOnly)
}
