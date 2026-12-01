package scheduler

import (
	"slices"
	"testing"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
)

func clockTimes(ts []time.Time) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.Format("15:04")
	}
	slices.Sort(out)
	return out
}

func nextSyncs(t *testing.T, sc *Scheduler, n int) []string {
	t.Helper()
	for _, j := range sc.s.Jobs() {
		if j.Name() == "sync" {
			ts, err := j.NextRuns(n)
			if err != nil {
				t.Fatal(err)
			}
			return clockTimes(ts)
		}
	}
	t.Fatal("no sync job")
	return nil
}

func TestSyncJobFromSettings(t *testing.T) {
	times := config.DefaultSettings()
	times.Schedule, times.Times = "", []string{"18:30", "06:00"}
	sc, err := newSync(time.UTC, times, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Stop()
	if got := nextSyncs(t, sc, 2); !slices.Equal(got, []string{"06:00", "18:30"}) {
		t.Fatalf("next runs = %v", got)
	}

	cron := config.DefaultSettings()
	cron.Schedule = "15 7 * * *"
	if err := sc.Reschedule(cron); err != nil {
		t.Fatal(err)
	}
	if got := nextSyncs(t, sc, 1); !slices.Equal(got, []string{"07:15"}) {
		t.Fatalf("after reschedule = %v", got)
	}
	if sc.NextSync().IsZero() {
		t.Fatal("NextSync lost the job")
	}
}

func TestSyncJobRejectsBadSettings(t *testing.T) {
	bad := config.DefaultSettings()
	bad.Schedule, bad.Times = "", []string{"6"}
	if _, err := jobDefinition(bad); err == nil {
		t.Fatal("bad time accepted")
	}
}
