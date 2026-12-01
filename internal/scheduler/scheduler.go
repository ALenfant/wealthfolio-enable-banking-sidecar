// Package scheduler runs the periodic jobs (DESIGN.md §12.1): unattended
// syncs, session checks and housekeeping.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"github.com/robfig/cron/v3"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/app"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
)

const (
	consentCheckCron = "30 5 * * *" // daily, before the default morning sync
	housekeepingCron = "15 4 * * *"
	syncTimeout      = time.Hour
)

// Scheduler wraps the gocron scheduler.
type Scheduler struct {
	s      gocron.Scheduler
	mu     sync.Mutex // guards syncID
	syncID uuid.UUID
	sync   func()
}

var singleton = gocron.WithSingletonMode(gocron.LimitModeReschedule)

// jobDefinition returns when the sync runs: at the times of day, or by the
// cron line.
func jobDefinition(st config.Settings) (gocron.JobDefinition, error) {
	if len(st.Times) == 0 {
		if _, err := cron.ParseStandard(st.Schedule); err != nil {
			return nil, fmt.Errorf("sync.schedule %q: %w", st.Schedule, err)
		}
		return gocron.CronJob(st.Schedule, false), nil
	}
	var at []gocron.AtTime
	for _, t := range st.Times {
		hm, err := time.Parse("15:04", t)
		if err != nil || len(t) != 5 {
			return nil, fmt.Errorf("sync.times: %q is not a time of day like 06:00", t)
		}
		at = append(at, gocron.NewAtTime(uint(hm.Hour()), uint(hm.Minute()), 0))
	}
	return gocron.DailyJob(1, gocron.NewAtTimes(at[0], at[1:]...)), nil
}

// newSync creates a started scheduler with only the sync job.
func newSync(loc *time.Location, st config.Settings, task func()) (*Scheduler, error) {
	s, err := gocron.NewScheduler(gocron.WithLocation(loc))
	if err != nil {
		return nil, err
	}
	def, err := jobDefinition(st)
	if err != nil {
		return nil, err
	}
	j, err := s.NewJob(def, gocron.NewTask(task), gocron.WithName("sync"), singleton)
	if err != nil {
		return nil, err
	}
	s.Start()
	return &Scheduler{s: s, syncID: j.ID(), sync: task}, nil
}

// Reschedule changes when the sync runs.
func (sc *Scheduler) Reschedule(st config.Settings) error {
	def, err := jobDefinition(st)
	if err != nil {
		return err
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	j, err := sc.s.Update(sc.syncID, def, gocron.NewTask(sc.sync), gocron.WithName("sync"), singleton)
	if err != nil {
		return err
	}
	sc.syncID = j.ID()
	return nil
}

// Start schedules the jobs and starts them. The initial session check runs
// immediately.
func Start(ctx context.Context, a *app.App) (*Scheduler, error) {
	log := a.Log
	sc, err := newSync(a.Location, a.Settings(), func() {
		runCtx, cancel := context.WithTimeout(ctx, syncTimeout)
		defer cancel()
		rep, err := a.Engine.Run(runCtx, syncer.Trigger{Name: "schedule"})
		switch {
		case errors.Is(err, syncer.ErrAlreadyRunning):
			log.Info("scheduled sync skipped: another sync is running")
		case err != nil:
			log.Error("scheduled sync failed", "error", err)
		default:
			log.Info("scheduled sync finished", "status", rep.Status, "accounts", len(rep.Accounts))
		}
		a.Notifier.AfterRun(ctx, rep)
	})
	if err != nil {
		return nil, err
	}
	s := sc.s

	checkSessions := func() {
		lost, err := a.Connect.CheckSessions(ctx)
		if err != nil {
			log.Warn("session check failed", "error", err)
		}
		for _, sess := range lost {
			log.Warn("bank connection needs re-authorisation", "bank", sess.AspspName, "status", sess.Status)
		}
		a.Notifier.CheckConsents(ctx, lost)
	}
	if _, err := s.NewJob(gocron.CronJob(consentCheckCron, false), gocron.NewTask(checkSessions),
		gocron.WithName("consent-check"), singleton, gocron.WithStartAt(gocron.WithStartImmediately())); err != nil {
		return nil, err
	}

	if _, err := s.NewJob(gocron.CronJob(housekeepingCron, false), gocron.NewTask(func() {
		if err := a.Store.Housekeep(ctx, time.Now()); err != nil {
			log.Warn("housekeeping failed", "error", err)
		}
	}), gocron.WithName("housekeeping"), singleton); err != nil {
		return nil, err
	}

	return sc, nil
}

// NextSync returns the next scheduled sync time (zero if unknown).
func (sc *Scheduler) NextSync() time.Time {
	for _, j := range sc.s.Jobs() {
		if j.Name() == "sync" {
			if t, err := j.NextRun(); err == nil {
				return t
			}
		}
	}
	return time.Time{}
}

// Stop waits for running jobs and stops the scheduler.
func (sc *Scheduler) Stop() error { return sc.s.Shutdown() }
