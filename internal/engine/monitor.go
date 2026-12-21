package engine

import (
	"fmt"
	"os"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/dest"
	"github.com/fadlee/firebird25-autobackup/internal/notify"
	"github.com/fadlee/firebird25-autobackup/internal/schedule"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// Disk is the space of one watched folder.
type Disk struct {
	Name  string
	Path  string
	Free  int64
	Total int64
	Low   bool
}

// Disks reports the staging folder and every local destination.
func (e *Engine) Disks() []Disk {
	limit := e.settingFloat(SetDiskLowPercent, 10)
	var out []Disk
	add := func(name, path string) {
		if _, err := os.Stat(path); err != nil {
			return
		}
		free, total, ok := dest.DiskSpace(path)
		if ok && total > 0 {
			out = append(out, Disk{name, path, free, total, float64(free)*100/float64(total) < limit})
		}
	}
	add("staging", e.StagingDir())
	rows, err := e.Store.Destinations()
	if err != nil {
		e.Log.Printf("disk check: %v", err)
	}
	for _, d := range rows {
		if d.Kind == "local" {
			add(d.Name, d.Config.Path)
		}
	}
	return out
}

// CheckDisk raises disk.low for folders below the threshold.
func (e *Engine) CheckDisk() {
	for _, d := range e.Disks() {
		if d.Low {
			e.Sink.Notify(notify.Event{Type: notify.DiskLow, Time: e.Now(), Target: d.Path,
				Message: fmt.Sprintf("%s (%s): only %s of %s free", d.Name, d.Path, Bytes(d.Free), Bytes(d.Total))})
		}
	}
}

// StaleAfter is how long a plan may go without a successful backup.
func (e *Engine) StaleAfter(p store.Plan) time.Duration {
	if p.StaleHours > 0 {
		return time.Duration(p.StaleHours) * time.Hour
	}
	const minimum = 26 * time.Hour
	s, err := schedule.Parse(p.Cron, e.Location(&p))
	if err != nil {
		return minimum
	}
	return max(2*schedule.Interval(s, e.Now()), minimum)
}

// Stale reports whether a database of a plan is overdue. A database that never
// succeeded counts from the creation of the plan.
func (e *Engine) Stale(p store.Plan, database string) (last time.Time, stale bool) {
	last, ok := e.Store.LastSuccess(p.ID, database)
	since := last
	if !ok {
		since = p.CreatedAt
	}
	return last, e.Now().Sub(since) > e.StaleAfter(p)
}

// CheckStale raises backup.stale for overdue databases of enabled plans.
func (e *Engine) CheckStale() {
	plans, err := e.Store.Plans()
	if err != nil {
		e.Log.Printf("stale check: %v", err)
		return
	}
	for _, p := range plans {
		if !p.Enabled {
			continue
		}
		databases, err := e.PlanDatabases(p)
		if err != nil {
			e.Log.Printf("stale check: %v", err)
			continue
		}
		for _, db := range databases {
			last, stale := e.Stale(p, db)
			if !stale {
				continue
			}
			msg := "no successful backup yet"
			if !last.IsZero() {
				msg = "last successful backup " + last.In(e.Location(&p)).Format("2006-01-02 15:04 MST")
			}
			e.Sink.Notify(notify.Event{Type: notify.BackupStale, Time: e.Now(), PlanID: p.ID, Plan: p.Name,
				Databases: []notify.Database{{Name: db, Status: "stale", Error: msg}}, Message: msg})
		}
	}
}
