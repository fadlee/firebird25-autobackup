package app

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/discovery"
	"github.com/fadlee/firebird25-autobackup/internal/retention"
	"github.com/fadlee/firebird25-autobackup/internal/schedule"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// NewPlan is a plan with the defaults of the form.
func NewPlan() store.Plan {
	return store.Plan{
		Enabled: true, Databases: []string{"*"}, Cron: "0 2 * * *", VerifyMode: "weekly", VerifyCron: "0 4 * * 0",
		CatchupHours: 24, TimeoutMinutes: 360,
	}
}

func (a *App) validatePlan(p *store.Plan) error {
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" || len(p.Name) > 100 {
		return invalid("the plan needs a name of at most 100 characters")
	}
	if slices.Contains(p.Databases, "*") {
		p.Databases = []string{"*"}
	}
	if len(p.Databases) == 0 {
		return invalid("choose at least one database, or all")
	}
	if !p.All() {
		for _, db := range p.Databases {
			if db != filepath.Base(db) || !discovery.IsDatabase(db) {
				return invalid("%q is not a database file name (*.fdb or *.BJDB)", db)
			}
		}
		slices.Sort(p.Databases)
		p.Databases = slices.Compact(p.Databases)
	}
	if p.Timezone != "" {
		if _, err := time.LoadLocation(p.Timezone); err != nil {
			return invalid("unknown timezone %q", p.Timezone)
		}
	}
	p.Cron = strings.TrimSpace(p.Cron)
	if _, err := schedule.Parse(p.Cron, time.UTC); err != nil {
		return invalid("schedule: %v", err)
	}
	switch p.VerifyMode {
	case "off", "every", "weekly":
	default:
		return invalid(`verification must be "off", "every" or "weekly"`)
	}
	if strings.TrimSpace(p.VerifyCron) == "" {
		p.VerifyCron = NewPlan().VerifyCron
	}
	if _, err := schedule.Parse(p.VerifyCron, time.UTC); err != nil {
		return invalid("verification schedule: %v", err)
	}
	if p.CatchupHours < 0 || p.CatchupHours > 24*31 {
		return invalid("the catch-up window must be between 0 and 744 hours")
	}
	if p.TimeoutMinutes < 1 || p.TimeoutMinutes > 7*24*60 {
		return invalid("the timeout must be between 1 minute and 7 days")
	}
	if p.StaleHours < 0 || p.StaleHours > 24*400 {
		return invalid("the stale threshold must be between 0 and 9600 hours")
	}
	if len(p.Destinations) == 0 {
		return invalid("choose at least one destination")
	}
	seen := map[int64]bool{}
	for _, d := range p.Destinations {
		row, err := a.Store.Destination(d.DestinationID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && !row.DeletedAt.IsZero()) {
			return invalid("destination %d does not exist", d.DestinationID)
		}
		if err != nil {
			return err
		}
		if seen[d.DestinationID] {
			return invalid("destination %q is listed twice", row.Name)
		}
		seen[d.DestinationID] = true
		if err := d.Retention.Validate(); err != nil {
			return invalid("retention for %s: %v", row.Name, err)
		}
	}
	return nil
}

// SavePlan creates or updates a plan. Changing when it runs never triggers an
// immediate run.
func (a *App) SavePlan(p *store.Plan) error {
	if err := a.validatePlan(p); err != nil {
		return err
	}
	var old store.Plan
	if p.ID > 0 {
		var err error
		if old, err = a.Store.Plan(p.ID); err != nil {
			return err
		}
	}
	others, err := a.Store.Plans()
	if err != nil {
		return err
	}
	for _, o := range others {
		if o.ID != p.ID && strings.EqualFold(o.Name, p.Name) {
			return invalid("a plan named %q already exists", o.Name)
		}
	}
	created := p.ID == 0
	if err := a.Store.SavePlan(p); err != nil {
		return err
	}
	if created || old.Cron != p.Cron || old.Timezone != p.Timezone || old.Enabled != p.Enabled ||
		old.VerifyCron != p.VerifyCron || old.VerifyMode != p.VerifyMode {
		return a.Engine.ResetSchedule(p.ID)
	}
	return nil
}

// PreviewRetention lists what the next run of the plan would delete at a
// destination under the proposed policy. It deletes nothing.
func (a *App) PreviewRetention(planID, destID int64, policy retention.Policy) ([]store.Backup, error) {
	plan, err := a.Store.Plan(planID)
	if err != nil {
		return nil, err
	}
	return a.PreviewFor(plan, destID, policy)
}

// PreviewFor is PreviewRetention for a plan as it is about to be saved.
func (a *App) PreviewFor(plan store.Plan, destID int64, policy retention.Policy) ([]store.Backup, error) {
	if err := policy.Validate(); err != nil {
		return nil, invalid("%v", err)
	}
	loc := a.Engine.Location(&plan)
	s, err := schedule.Parse(plan.Cron, loc)
	if err != nil {
		return nil, err
	}
	next := s.Next(a.Engine.Now())
	databases, err := a.Engine.PlanDatabases(plan)
	if err != nil {
		return nil, err
	}
	present, err := a.Engine.Databases()
	if err != nil {
		return nil, err
	}
	out := []store.Backup{}
	for _, db := range databases {
		// Retention only runs for a database that gets a new backup.
		if !slices.ContainsFunc(present, func(d discovery.Database) bool { return d.Name == db }) {
			continue
		}
		rows, err := a.Store.Backups(store.BackupFilter{PlanID: plan.ID, Database: db, DestinationID: destID})
		if err != nil {
			return nil, err
		}
		if plan.ID == 0 {
			continue
		}
		// Include the backup the next run will have added by then.
		items := []retention.Item{{ID: -1, Time: next}}
		byID := map[int64]store.Backup{}
		for _, b := range rows {
			items = append(items, retention.Item{ID: b.ID, Time: b.CreatedAt, KeepForever: b.KeepForever})
			byID[b.ID] = b
		}
		_, del := retention.Apply(items, policy, loc, next)
		for _, d := range del {
			out = append(out, byID[d.ID])
		}
	}
	return out, nil
}
