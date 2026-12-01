package web

import (
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
)

// nextRuns returns the next n sync times after now, in loc.
func nextRuns(s config.Settings, loc *time.Location, now time.Time, n int) []time.Time {
	now = now.In(loc)
	var out []time.Time
	if len(s.Times) == 0 {
		sched, err := cron.ParseStandard(s.Schedule)
		if err != nil {
			return nil
		}
		for t := now; len(out) < n; {
			t = sched.Next(t)
			if t.IsZero() {
				break
			}
			out = append(out, t)
		}
		return out
	}
	times := slices.Sorted(slices.Values(s.Times))
	for day := 0; len(out) < n && day <= n; day++ {
		d := now.AddDate(0, 0, day)
		for _, hm := range times {
			c, err := time.Parse("15:04", hm)
			if err != nil {
				continue
			}
			t := time.Date(d.Year(), d.Month(), d.Day(), c.Hour(), c.Minute(), 0, 0, loc)
			if t.After(now) && len(out) < n {
				out = append(out, t)
			}
		}
	}
	return out
}

// scheduleView is the schedule editor as rendered.
type scheduleView struct {
	Times    []string // MaxSyncTimes entries, empty when unused
	Cron     string
	UseCron  bool
	Next     []string
	Frequent bool // more syncs a day than banks usually allow
	Lock     string
	Error    string
}

func (s *Server) scheduleView(form *settingsForm) scheduleView {
	cur := s.App.Settings()
	v := scheduleView{Times: make([]string, config.MaxSyncTimes), Cron: cur.Schedule, UseCron: len(cur.Times) == 0}
	copy(v.Times, cur.Times)
	for _, path := range []string{"sync.schedule", "sync.times"} {
		if name := s.App.Locks[path]; name != "" {
			v.Lock = name
		}
	}
	now := s.Now().In(s.App.Location)
	for _, t := range nextRuns(cur, s.App.Location, now, 3) {
		v.Next = append(v.Next, t.Format("Mon 2 Jan 15:04"))
	}
	day := nextRuns(cur, s.App.Location, now, config.MaxSyncTimes+1)
	v.Frequent = len(day) > config.MaxSyncTimes && day[config.MaxSyncTimes].Sub(day[0]) < 24*time.Hour
	if form != nil && form.Section == "schedule" {
		v.Times = make([]string, config.MaxSyncTimes)
		copy(v.Times, strings.Split(form.Values["sync.times"], ","))
		v.Cron, v.UseCron = form.Values["sync.schedule"], form.Values["sync.schedule"] != ""
		for _, path := range []string{"sync.times", "sync.schedule"} {
			if msg := form.Errors[path]; msg != "" {
				v.Error = msg
			}
		}
	}
	return v
}

// saveSchedule stores the times of day, or the cron line.
func (s *Server) saveSchedule(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	var times []string
	for _, t := range r.PostForm["sync.times"] {
		if t = strings.TrimSpace(t); t != "" {
			times = append(times, t)
		}
	}
	slices.Sort(times)
	cronLine := strings.TrimSpace(r.PostForm.Get("sync.schedule"))
	form := &settingsForm{Section: "schedule", Errors: map[string]string{},
		Values: map[string]string{"sync.times": strings.Join(times, ","), "sync.schedule": cronLine}}
	next := s.App.Settings()
	switch {
	case len(times) > 0 && cronLine != "":
		form.Errors["sync.schedule"] = "Use either times of day or a cron line, not both."
	case len(times) == 0 && cronLine == "":
		def := config.DefaultSettings()
		next.Schedule, next.Times = def.Schedule, def.Times
	default:
		next.Schedule, next.Times = cronLine, times
	}
	if len(form.Errors) == 0 {
		errs, err := s.App.ApplySettingsFields(r.Context(), next, []string{"sync.schedule", "sync.times"})
		if err != nil {
			s.fail(w, r, err)
			return
		}
		for path, msg := range errs {
			if path == "sync.times" {
				msg = "Times of day " + msg
			} else if path == "sync.schedule" {
				msg = "The cron line " + strings.TrimPrefix(msg, "is ")
			}
			form.Errors[path] = sentence(msg)
		}
	}
	if len(form.Errors) > 0 {
		s.renderSettings(w, r, http.StatusUnprocessableEntity, form)
		return
	}
	redirectMsg(w, r, "/settings#section-schedule", "msg", "Saved. Next sync: "+s.nextSyncText()+".")
}

func (s *Server) nextSyncText() string {
	runs := nextRuns(s.App.Settings(), s.App.Location, s.Now(), 1)
	if len(runs) == 0 {
		return "unknown"
	}
	return runs[0].Format("Mon 2 Jan 15:04")
}
