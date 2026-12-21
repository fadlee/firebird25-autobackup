package app

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/engine"
	"github.com/fadlee/firebird25-autobackup/internal/notify"
)

// Settings are the global options.
type Settings struct {
	Timezone       string  `json:"timezone"`
	StagingDir     string  `json:"staging_dir"`
	HistoryDays    int     `json:"history_days"`
	AlertLanguage  string  `json:"alert_language"`
	DiskFactor     float64 `json:"disk_factor"`
	DiskLowPercent float64 `json:"disk_low_percent"`
	ServerName     string  `json:"server_name"`
	BaseURL        string  `json:"base_url"`
}

// Settings returns the current values, with defaults filled in.
func (a *App) Settings() Settings {
	get := a.Store.Setting
	days, err := strconv.Atoi(get(engine.SetHistoryDays, ""))
	if err != nil {
		days = engine.DefaultHistoryDays
	}
	float := func(key string, def float64) float64 {
		v, err := strconv.ParseFloat(get(key, ""), 64)
		if err != nil {
			return def
		}
		return v
	}
	return Settings{
		Timezone:       get(engine.SetTimezone, "UTC"),
		StagingDir:     a.Engine.StagingDir(),
		HistoryDays:    days,
		AlertLanguage:  get(engine.SetAlertLanguage, "en"),
		DiskFactor:     float(engine.SetDiskFactor, 1.2),
		DiskLowPercent: float(engine.SetDiskLowPercent, 10),
		ServerName:     get(engine.SetServerName, ""),
		BaseURL:        get(engine.SetBaseURL, ""),
	}
}

// SaveSettings validates and stores all of them.
func (a *App) SaveSettings(s Settings) error {
	if _, err := time.LoadLocation(s.Timezone); err != nil || s.Timezone == "" {
		return invalid("unknown timezone %q", s.Timezone)
	}
	s.StagingDir = strings.TrimSpace(s.StagingDir)
	if s.StagingDir == a.Engine.Cfg.DefaultStagingDir() {
		s.StagingDir = ""
	}
	if s.StagingDir != "" {
		if !filepath.IsAbs(s.StagingDir) || filepath.Clean(s.StagingDir) == "/" {
			return invalid("the staging folder must be an absolute path below /")
		}
		s.StagingDir = filepath.Clean(s.StagingDir)
		if within(s.StagingDir, a.Engine.Cfg.DataDir) {
			return invalid("the staging folder must not be inside the database folder")
		}
		rows, err := a.Store.Destinations()
		if err != nil {
			return err
		}
		for _, d := range rows {
			if d.Kind == "local" && (within(d.Config.Path, s.StagingDir) || within(s.StagingDir, d.Config.Path)) {
				return invalid("the staging folder overlaps the destination %q", d.Name)
			}
		}
	}
	if s.HistoryDays < 1 || s.HistoryDays > 3650 {
		return invalid("history must be kept between 1 and 3650 days")
	}
	if !slices.Contains(notify.Languages, s.AlertLanguage) {
		return invalid("unknown language %q", s.AlertLanguage)
	}
	if !(s.DiskFactor >= 0.1 && s.DiskFactor <= 10) {
		return invalid("the disk factor must be between 0.1 and 10")
	}
	if !(s.DiskLowPercent >= 0 && s.DiskLowPercent <= 90) {
		return invalid("the disk threshold must be between 0 and 90 percent")
	}
	s.BaseURL = strings.TrimRight(strings.TrimSpace(s.BaseURL), "/")
	if s.BaseURL != "" && !isHTTPURL(s.BaseURL) {
		return invalid("the base URL must start with http:// or https://")
	}
	timezoneChanged := a.Store.Setting(engine.SetTimezone, "UTC") != s.Timezone
	format := func(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }
	for key, value := range map[string]string{
		engine.SetTimezone: s.Timezone, engine.SetStagingDir: s.StagingDir, engine.SetHistoryDays: strconv.Itoa(s.HistoryDays),
		engine.SetAlertLanguage: s.AlertLanguage, engine.SetDiskFactor: format(s.DiskFactor),
		engine.SetDiskLowPercent: format(s.DiskLowPercent), engine.SetServerName: strings.TrimSpace(s.ServerName),
		engine.SetBaseURL: s.BaseURL,
	} {
		if err := a.Store.SetSetting(key, value); err != nil {
			return err
		}
	}
	if timezoneChanged {
		plans, err := a.Store.Plans()
		if err != nil {
			return err
		}
		for _, p := range plans {
			if p.Timezone == "" {
				if err := a.Engine.ResetSchedule(p.ID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
