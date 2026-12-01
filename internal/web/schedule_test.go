package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
)

func TestNextRuns(t *testing.T) {
	paris, _ := time.LoadLocation("Europe/Paris")
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, paris)
	s := config.DefaultSettings()
	s.Schedule, s.Times = "", []string{"18:30", "06:00"}
	got := nextRuns(s, paris, now, 3)
	want := []string{"2026-11-24 18:30", "2026-11-25 06:00", "2026-11-25 18:30"}
	for i, w := range want {
		if i >= len(got) || got[i].Format("2006-01-02 15:04") != w {
			t.Fatalf("times: got %v, want %v", got, want)
		}
	}
	s.Schedule, s.Times = "0 6 * * 1", nil
	if got := nextRuns(s, paris, now, 1); len(got) != 1 || got[0].Format("2006-01-02 15:04") != "2026-11-30 06:00" {
		t.Fatalf("cron: %v", got)
	}
}

func TestScheduleEditor(t *testing.T) {
	e := newEnv(t)
	var applied []config.Settings
	e.app.OnScheduleChange = func(s config.Settings) error { applied = append(applied, s); return nil }
	e.login(t)
	_, body := e.get(t, "/settings")
	sec := section(t, body, "schedule")
	if strings.Count(sec, `type="time" name="sync.times"`) != config.MaxSyncTimes || !strings.Contains(sec, `value="0 6 * * *"`) ||
		!strings.Contains(sec, "Next runs:") {
		t.Fatalf("editor:\n%s", sec)
	}

	resp, _ := e.post(t, "/settings/schedule", url.Values{"sync.times": {"18:00", "06:00", "", ""}, "sync.schedule": {""}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("times: %d", resp.StatusCode)
	}
	if v, _ := storedSetting(t, e, "sync.times"); v != `["06:00","18:00"]` {
		t.Fatalf("stored times %q", v)
	}
	if v, _ := storedSetting(t, e, "sync.schedule"); v != `""` {
		t.Fatalf("stored schedule %q", v)
	}
	if len(applied) != 1 || len(applied[0].Times) != 2 {
		t.Fatalf("scheduler not updated: %v", applied)
	}
	_, body = e.get(t, "/settings")
	if sec := section(t, body, "schedule"); !strings.Contains(sec, `value="06:00"`) || !strings.Contains(sec, `value="18:00"`) {
		t.Errorf("times not shown:\n%s", sec)
	}

	e.post(t, "/settings/schedule", url.Values{"sync.times": {"", "", "", ""}, "sync.schedule": {"15 7 * * *"}})
	if _, ok := storedSetting(t, e, "sync.times"); ok {
		t.Error("times kept with a cron line")
	}
	if v, _ := storedSetting(t, e, "sync.schedule"); v != `"15 7 * * *"` {
		t.Errorf("stored schedule %q", v)
	}

	resp, body = e.post(t, "/settings/schedule", url.Values{"sync.times": {"06:00"}, "sync.schedule": {"15 7 * * *"}})
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(section(t, body, "schedule"), "Use either times of day or a cron line") {
		t.Errorf("both: %d", resp.StatusCode)
	}
	resp, body = e.post(t, "/settings/schedule", url.Values{"sync.schedule": {"every day"}})
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(section(t, body, "schedule"), `value="every day"`) {
		t.Errorf("bad cron: %d", resp.StatusCode)
	}
}

func TestFrequentScheduleWarns(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	e.post(t, "/settings/schedule", url.Values{"sync.schedule": {"0 * * * *"}})
	_, body := e.get(t, "/settings")
	if c := enclosingClass(t, section(t, body, "schedule"), "Banks usually allow about 4"); c != "flash warn" {
		t.Fatalf("warning class %q", c)
	}
}
