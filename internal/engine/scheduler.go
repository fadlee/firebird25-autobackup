package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/notify"
	"github.com/fadlee/firebird25-autobackup/internal/schedule"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// Schedule kinds in schedule_state.
const (
	scheduleBackup = store.KindBackup
	scheduleVerify = store.KindVerify
)

// onTime is how late a fire may be handled and still count as scheduled.
const onTime = time.Minute

// Tick enqueues what is due. It is also the catch-up at startup: a long pause
// yields at most one job per plan.
func (e *Engine) Tick() {
	plans, err := e.Store.Plans()
	if err != nil {
		e.Log.Printf("scheduler: %v", err)
		return
	}
	for _, p := range plans {
		if !p.Enabled {
			continue
		}
		e.tickOne(p, scheduleBackup, p.Cron)
		if p.VerifyMode == "weekly" {
			e.tickOne(p, scheduleVerify, p.VerifyCron)
		}
	}
}

func (e *Engine) tickOne(p store.Plan, kind, expr string) {
	s, err := schedule.Parse(expr, e.Location(&p))
	if err != nil {
		e.Log.Printf("scheduler: plan %s: %q: %v", p.Name, expr, err)
		return
	}
	now := e.Now()
	last, ok := e.Store.LastFire(p.ID, kind)
	// No state yet, or the clock went backwards: start from now.
	if !ok || last.After(now) {
		if err := e.Store.SetLastFire(p.ID, kind, now); err != nil {
			e.Log.Printf("scheduler: %v", err)
		}
		return
	}
	window := max(time.Duration(p.CatchupHours)*time.Hour, onTime)
	fire, missed := schedule.Due(s, last, now, window)
	if fire.IsZero() && !missed {
		return
	}
	mark := fire
	if missed {
		mark = now
		if kind == scheduleBackup {
			e.Log.Printf("scheduler: plan %s missed its run", p.Name)
			e.Sink.Notify(notify.Event{Type: notify.ScheduleMissed, Time: now, PlanID: p.ID, Plan: p.Name,
				Message: fmt.Sprintf("a scheduled run of %q was missed and is too old to catch up", p.Name)})
		}
	} else {
		req := Request{Kind: kind, PlanID: p.ID, Trigger: "schedule"}
		if now.Sub(fire) > onTime {
			req.Trigger = "catchup"
		}
		if kind == scheduleVerify {
			if req.Backups, err = e.NewestBackups(p); err != nil {
				e.Log.Printf("scheduler: %v", err)
				return
			}
		}
		if kind == scheduleBackup || len(req.Backups) > 0 {
			if _, err := e.Enqueue(req); err != nil {
				e.Log.Printf("scheduler: plan %s: %v", p.Name, err)
				return
			}
		}
	}
	if err := e.Store.SetLastFire(p.ID, kind, mark); err != nil {
		e.Log.Printf("scheduler: %v", err)
	}
}

// ResetSchedule makes a changed plan count fire times from now, so that editing
// a cron expression never triggers an immediate run.
func (e *Engine) ResetSchedule(planID int64) error {
	now := e.Now()
	if err := e.Store.SetLastFire(planID, scheduleBackup, now); err != nil {
		return err
	}
	return e.Store.SetLastFire(planID, scheduleVerify, now)
}

// Schedule runs Tick, the stale check and housekeeping until ctx is done.
func (e *Engine) Schedule(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var lastStale, lastClean time.Time
	for {
		e.Tick()
		now := e.Now()
		if now.Sub(lastStale) >= 15*time.Minute {
			// Skip the first pass so a catch-up run gets the chance to start.
			if !lastStale.IsZero() {
				e.CheckStale()
				e.CheckDisk()
			}
			lastStale = now
		}
		if now.Sub(lastClean) >= 24*time.Hour {
			e.Housekeep()
			lastClean = now
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
