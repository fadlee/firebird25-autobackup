package app

import (
	"context"
	"fmt"

	"github.com/fadlee/firebird25-autobackup/internal/retention"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// Export is the configuration without secrets. Plans and webhooks refer to
// each other by name.
type Export struct {
	Version      int                 `json:"version"`
	Settings     Settings            `json:"settings"`
	Destinations []ExportDestination `json:"destinations"`
	Plans        []ExportPlan        `json:"plans"`
	Webhooks     []ExportWebhook     `json:"webhooks"`
}

// ExportDestination is a destination without its keys.
type ExportDestination struct {
	Name   string           `json:"name"`
	Kind   string           `json:"kind"`
	Config store.DestConfig `json:"config"`
}

// ExportRetention is a plan's rule for a destination.
type ExportRetention struct {
	Destination string           `json:"destination"`
	Retention   retention.Policy `json:"retention"`
}

// ExportPlan is a plan.
type ExportPlan struct {
	Name           string            `json:"name"`
	Enabled        bool              `json:"enabled"`
	Databases      []string          `json:"databases"`
	Cron           string            `json:"cron"`
	Timezone       string            `json:"timezone,omitempty"`
	VerifyMode     string            `json:"verify_mode"`
	VerifyCron     string            `json:"verify_cron"`
	CatchupHours   int               `json:"catchup_hours"`
	TimeoutMinutes int               `json:"timeout_minutes"`
	StaleHours     int               `json:"stale_hours,omitempty"`
	Destinations   []ExportRetention `json:"destinations"`
}

// ExportWebhook is a webhook without its secret.
type ExportWebhook struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	URL      string   `json:"url,omitempty"`
	Events   []string `json:"events"`
	Plans    []string `json:"plans,omitempty"`
	Language string   `json:"language,omitempty"`
	Enabled  bool     `json:"enabled"`
}

// Export collects the configuration.
func (a *App) Export() (Export, error) {
	out := Export{Version: 1, Settings: a.Settings(), Destinations: []ExportDestination{}, Plans: []ExportPlan{}, Webhooks: []ExportWebhook{}}
	if out.Settings.StagingDir == a.Engine.Cfg.DefaultStagingDir() {
		out.Settings.StagingDir = ""
	}
	dests, err := a.Store.Destinations()
	if err != nil {
		return out, err
	}
	destName := map[int64]string{}
	for _, d := range dests {
		destName[d.ID] = d.Name
		out.Destinations = append(out.Destinations, ExportDestination{d.Name, d.Kind, d.Config})
	}
	plans, err := a.Store.Plans()
	if err != nil {
		return out, err
	}
	planName := map[int64]string{}
	for _, p := range plans {
		planName[p.ID] = p.Name
		e := ExportPlan{Name: p.Name, Enabled: p.Enabled, Databases: p.Databases, Cron: p.Cron, Timezone: p.Timezone,
			VerifyMode: p.VerifyMode, VerifyCron: p.VerifyCron, CatchupHours: p.CatchupHours, TimeoutMinutes: p.TimeoutMinutes,
			StaleHours: p.StaleHours}
		for _, d := range p.Destinations {
			e.Destinations = append(e.Destinations, ExportRetention{destName[d.DestinationID], d.Retention})
		}
		out.Plans = append(out.Plans, e)
	}
	hooks, err := a.Store.Webhooks()
	if err != nil {
		return out, err
	}
	for _, w := range hooks {
		e := ExportWebhook{Name: w.Name, Kind: w.Kind, URL: w.URL, Events: w.Events, Language: w.Language, Enabled: w.Enabled}
		for _, id := range w.PlanIDs {
			if n := planName[id]; n != "" {
				e.Plans = append(e.Plans, n)
			}
		}
		out.Webhooks = append(out.Webhooks, e)
	}
	return out, nil
}

// Import adds and updates by name; what the file does not mention stays.
// Secrets of existing entries are kept. It returns what needs attention.
func (a *App) Import(_ context.Context, in Export) ([]string, error) {
	if in.Version != 1 {
		return nil, invalid("unsupported configuration version %d", in.Version)
	}
	var notes []string
	note := func(format string, args ...any) { notes = append(notes, fmt.Sprintf(format, args...)) }

	if err := a.SaveSettings(in.Settings); err != nil {
		note("settings not imported: %v", err)
	}
	destIDs := map[string]int64{}
	dests, err := a.Store.Destinations()
	if err != nil {
		return notes, err
	}
	for _, d := range dests {
		destIDs[d.Name] = d.ID
	}
	for _, d := range in.Destinations {
		row := store.Destination{ID: destIDs[d.Name], Name: d.Name, Kind: d.Kind, Config: d.Config}
		if row.ID > 0 {
			old, err := a.Store.Destination(row.ID)
			if err != nil {
				return notes, err
			}
			if old.Kind != d.Kind {
				note("destination %q: the kind differs, not imported", d.Name)
				continue
			}
		}
		if d.Kind == "s3" && !a.Engine.Box.Ready() {
			note("destination %q: not imported, BACKUP_SECRET_KEY is not set", d.Name)
			continue
		}
		// Validate like the form, without requiring keys or a connection.
		check := DestinationInput{ID: row.ID, Name: d.Name, Kind: d.Kind, Config: d.Config}
		missingKeys := d.Kind == "s3"
		if missingKeys && row.ID > 0 {
			old, _ := a.Store.Destination(row.ID)
			missingKeys = len(old.Secret) == 0
		}
		if missingKeys {
			check.AccessKey, check.SecretKey = "placeholder", "placeholder"
		}
		built, err := a.buildDestination(check)
		if err != nil {
			note("destination %q: %v", d.Name, err)
			continue
		}
		if missingKeys {
			built.Secret = nil
			note("destination %q: enter its access key and secret key", d.Name)
		}
		if row.ID == 0 {
			built.Config.Flat = d.Kind == "local" && d.Config.Flat
		}
		if err := a.Store.SaveDestination(&built); err != nil {
			return notes, err
		}
		destIDs[d.Name] = built.ID
	}

	planIDs := map[string]int64{}
	plans, err := a.Store.Plans()
	if err != nil {
		return notes, err
	}
	for _, p := range plans {
		planIDs[p.Name] = p.ID
	}
	for _, p := range in.Plans {
		plan := store.Plan{ID: planIDs[p.Name], Name: p.Name, Enabled: p.Enabled, Databases: p.Databases, Cron: p.Cron,
			Timezone: p.Timezone, VerifyMode: p.VerifyMode, VerifyCron: p.VerifyCron, CatchupHours: p.CatchupHours,
			TimeoutMinutes: p.TimeoutMinutes, StaleHours: p.StaleHours}
		for _, d := range p.Destinations {
			id, ok := destIDs[d.Destination]
			if !ok {
				note("plan %q: unknown destination %q skipped", p.Name, d.Destination)
				continue
			}
			plan.Destinations = append(plan.Destinations, store.PlanDestination{DestinationID: id, Retention: d.Retention})
		}
		if err := a.SavePlan(&plan); err != nil {
			note("plan %q: %v", p.Name, err)
			continue
		}
		planIDs[p.Name] = plan.ID
	}

	hookIDs := map[string]store.Webhook{}
	hooks, err := a.Store.Webhooks()
	if err != nil {
		return notes, err
	}
	for _, w := range hooks {
		hookIDs[w.Name] = w
	}
	for _, w := range in.Webhooks {
		old := hookIDs[w.Name]
		row := store.Webhook{ID: old.ID, Name: w.Name, Kind: w.Kind, URL: w.URL, Events: w.Events, Language: w.Language,
			Enabled: w.Enabled, Secret: old.Secret, PlanIDs: []int64{}}
		for _, n := range w.Plans {
			if id, ok := planIDs[n]; ok {
				row.PlanIDs = append(row.PlanIDs, id)
			}
		}
		if len(w.Plans) > 0 && len(row.PlanIDs) == 0 {
			// An empty filter would mean every plan.
			row.Enabled = false
			note("webhook %q: none of its plans exist, imported disabled", w.Name)
		}
		if old.ID > 0 {
			if old.Kind != w.Kind {
				note("webhook %q: the kind differs, not imported", w.Name)
				continue
			}
			if _, err := a.SaveWebhook(WebhookInput{ID: old.ID, Name: row.Name, Kind: row.Kind, URL: row.URL,
				Events: row.Events, PlanIDs: row.PlanIDs, Language: row.Language, Enabled: row.Enabled}); err != nil {
				note("webhook %q: %v", w.Name, err)
			}
			continue
		}
		row.Enabled = false
		note("webhook %q: enter its secret, then enable it", w.Name)
		if _, err := a.SaveWebhook(WebhookInput{Name: row.Name, Kind: row.Kind, URL: row.URL, Events: row.Events,
			PlanIDs: row.PlanIDs, Language: row.Language, Secret: placeholderSecret(row.Kind)}); err != nil {
			note("webhook %q: %v", w.Name, err)
			continue
		}
		// Drop the placeholder again.
		saved, err := a.Store.Webhooks()
		if err != nil {
			return notes, err
		}
		for _, s := range saved {
			if s.Name == row.Name {
				s.Secret = nil
				if err := a.Store.SaveWebhook(&s); err != nil {
					return notes, err
				}
			}
		}
	}
	return notes, nil
}

// placeholderSecret passes validation while an imported webhook is validated.
func placeholderSecret(kind string) string {
	switch kind {
	case "slack", "discord", "gchat":
		return "https://placeholder.invalid/"
	}
	return "placeholder"
}
