// Package app holds the operations shared by the CLI, the JSON API and the
// web UI: validation, first-boot seeding, catalog actions.
package app

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/engine"
	"github.com/fadlee/firebird25-autobackup/internal/notify"
	"github.com/fadlee/firebird25-autobackup/internal/retention"
	"github.com/fadlee/firebird25-autobackup/internal/schedule"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// Settings only this package uses.
const (
	setSeeded          = "seeded"
	setLegacyDismissed = "legacy_dismissed"
)

// App is the service layer.
type App struct {
	Engine   *engine.Engine
	Store    *store.Store
	Notifier *notify.Notifier
}

// New wraps an engine and connects its events to the webhooks.
func New(e *engine.Engine) *App {
	n := notify.New(e.Store, e.Box)
	n.Log, n.Now = e.Log, func() time.Time { return e.Now() }
	e.Sink = n
	return &App{Engine: e, Store: e.Store, Notifier: n}
}

// ValidationError is a problem with what the admin entered.
type ValidationError struct{ Msg string }

func (e ValidationError) Error() string { return e.Msg }

func invalid(format string, args ...any) error {
	return ValidationError{fmt.Sprintf(format, args...)}
}

// Seed creates the default destination and plan from the legacy environment on
// the first start. It returns the warnings to log.
func (a *App) Seed() ([]string, error) {
	cfg := a.Engine.Cfg
	var warnings []string
	first := a.Store.Setting(setSeeded, "") == ""
	seeds := []struct{ name, value string }{
		{"BACKUP_CRON", cfg.SeedCron},
		{"BACKUP_DATABASES", cfg.SeedDatabases},
		{"BACKUP_RETENTION_DAYS", cfg.SeedRetentionDays},
		{"TZ", cfg.SeedTZ},
	}
	for _, s := range seeds {
		if s.value == "" {
			continue
		}
		if first {
			warnings = append(warnings, s.name+" was used once to seed the configuration and is now ignored; change it in the web UI")
		} else if s.name != "TZ" {
			warnings = append(warnings, s.name+" is ignored; the configuration lives in the web UI")
		}
	}
	if !first {
		return warnings, nil
	}

	tz := cfg.SeedTZ
	if tz == "" {
		tz = "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		warnings = append(warnings, fmt.Sprintf("unknown timezone %q, using UTC", tz))
		tz = "UTC"
	}
	host, _ := os.Hostname()
	for k, v := range map[string]string{engine.SetTimezone: tz, engine.SetAlertLanguage: "en", engine.SetServerName: host} {
		if err := a.Store.SetSetting(k, v); err != nil {
			return warnings, err
		}
	}

	dests, err := a.Store.Destinations()
	if err != nil {
		return warnings, err
	}
	if len(dests) == 0 {
		d := store.Destination{Name: "local", Kind: "local", Config: store.DestConfig{Path: cfg.BackupDir, Flat: true}}
		if err := os.MkdirAll(cfg.BackupDir, 0o755); err != nil {
			return warnings, err
		}
		if err := a.Store.SaveDestination(&d); err != nil {
			return warnings, err
		}
		dests = append(dests, d)
	}
	plans, err := a.Store.Plans()
	if err != nil {
		return warnings, err
	}
	if len(plans) == 0 {
		p := NewPlan()
		p.Name = "default"
		if cron := strings.TrimSpace(cfg.SeedCron); cron != "" {
			if _, err := schedule.Parse(cron, time.UTC); err != nil {
				warnings = append(warnings, fmt.Sprintf("BACKUP_CRON %q is not usable (%v); using %q", cron, err, p.Cron))
			} else {
				p.Cron = schedule.Normalize(cron)
			}
		}
		var names []string
		for _, n := range strings.Split(cfg.SeedDatabases, ",") {
			if n = strings.TrimSpace(n); n != "" {
				names = append(names, n)
			}
		}
		if len(names) > 0 {
			p.Databases = names
		}
		days := 7
		if v := strings.TrimSpace(cfg.SeedRetentionDays); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 100000 {
				days = n
			} else {
				warnings = append(warnings, fmt.Sprintf("BACKUP_RETENTION_DAYS %q is not a number; using 7", v))
			}
		}
		p.Destinations = []store.PlanDestination{{DestinationID: dests[0].ID, Retention: retention.Simple(days, 3)}}
		if err := a.Store.SavePlan(&p); err != nil {
			return warnings, err
		}
	}
	return warnings, a.Store.SetSetting(setSeeded, "1")
}
